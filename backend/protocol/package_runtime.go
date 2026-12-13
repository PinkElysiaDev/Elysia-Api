package protocol

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// --- package_continuation.go ---

type ProtocolContinuationMapping struct {
	Extract        *Expression                 `json:"extract,omitempty"`
	EncodeResponse *ProtocolContinuationOutput `json:"encode_response,omitempty"`
	EncodeEvent    *ProtocolContinuationOutput `json:"encode_event,omitempty"`
}

// ProtocolContinuationOutput renders a carrier at a declared boundary. Emitted
// observes actual final token values without access to the planned token list.
type ProtocolContinuationOutput struct {
	When    *Expression `json:"when,omitempty"`
	Program Expression  `json:"program"`
	Emitted Expression  `json:"emitted"`
}

type compiledContinuation struct {
	extract         runtimeExpression
	marker          string
	response, event *compiledContinuationOutput
}

type compiledContinuationOutput struct {
	when, program, emitted runtimeExpression
}

func (compiled *Compiled) compileContinuation(declaration *ProtocolContinuationMapping, compiler *expressionCompiler) error {
	if declaration == nil {
		return nil
	}
	entry := &compiledContinuation{}
	if declaration.Extract != nil {
		if !compiled.Supports(DecodeRequest) {
			return fmt.Errorf("/mapping/continuation/extract: requires request decoding")
		}
		plan, err := compiler.compilePlan(*declaration.Extract, "/mapping/continuation/extract", expressionScope{wireCapture: true}, 1)
		if err != nil {
			return err
		}
		if !isAssignable(plan.expression.result, ArrayType) {
			return fmt.Errorf("/mapping/continuation/extract: requires a selection array")
		}
		entry.extract, err = compiler.compileRuntimeExpression(plan)
		if err != nil {
			return err
		}
		entry.marker = extractContinuationMarkerFromPlan(plan)
	}
	for _, item := range []struct {
		direction Direction
		name      string
		value     *ProtocolContinuationOutput
		target    **compiledContinuationOutput
	}{
		{EncodeResponse, "encode_response", declaration.EncodeResponse, &entry.response}, {EncodeEvent, "encode_event", declaration.EncodeEvent, &entry.event},
	} {
		if item.value == nil {
			continue
		}
		at := "/mapping/continuation/" + item.name
		if !compiled.Supports(item.direction) || item.direction == EncodeEvent && item.value.When == nil {
			return fmt.Errorf("%s: requires its encoding direction and an explicit event boundary", at)
		}
		scope := expressionScope{canReadContinuation: true, canReadOutputStream: item.direction == EncodeEvent}
		plan, err := compileContinuationOutput(item.value, compiler, at, scope, item.direction)
		if err != nil {
			return err
		}
		*item.target = plan
	}
	compiled.packagePlan.continuation = entry
	return nil
}

func compileContinuationOutput(value *ProtocolContinuationOutput, compiler *expressionCompiler, path string, scope expressionScope, direction Direction) (*compiledContinuationOutput, error) {
	plan := &compiledContinuationOutput{}
	var err error
	plan.when, err = compileWireRuntimePredicate(value.When, path+"/when", scope, compiler, 1)
	if err != nil {
		return nil, err
	}
	program, err := compiler.compilePlan(value.Program, path+"/program", scope, 1)
	if err != nil {
		return nil, err
	}
	kind := ObjectType
	if direction == EncodeEvent {
		kind = ArrayType
	}
	if !isAssignable(program.expression.result, kind) {
		return nil, fmt.Errorf("%s/program: unexpected carrier output type", path)
	}
	emitted, err := compiler.compilePlan(value.Emitted, path+"/emitted", expressionScope{isWireContract: true}, 1)
	if err != nil {
		return nil, err
	}
	if !isAssignable(emitted.expression.result, ArrayType) {
		return nil, fmt.Errorf("%s/emitted: requires token array", path)
	}
	plan.program, err = compiler.compileRuntimeExpression(program)
	if err != nil {
		return nil, err
	}
	plan.emitted, err = compiler.compileRuntimeExpression(emitted)
	return plan, err
}

func (compiled *Compiled) continuationOutput(direction Direction) *compiledContinuationOutput {
	if compiled.packagePlan.continuation == nil {
		return nil
	}
	switch direction {
	case EncodeResponse:
		return compiled.packagePlan.continuation.response
	case EncodeEvent:
		return compiled.packagePlan.continuation.event
	}
	return nil
}

// HasContinuationCarrier reports whether this pinned target can render gateway
// carriers in the selected client output direction.
func (compiled *Compiled) HasContinuationCarrier(direction Direction) bool {
	return compiled.continuationOutput(direction) != nil
}

// --- package_execute.go ---

type packageExecution struct {
	reader *valueReader
}

func (compiled *Compiled) preparePackageExecution(direction Direction, state evaluation, limits Limits, options EvaluationContext) (*packageExecution, error) {
	execution := &packageExecution{}
	if state.inputView != nil {
		execution.reader = &state.inputView.owned
	} else {
		execution.reader = requestValueReader(state.input)
	}
	state.valueReader = execution.reader
	if err := compiled.preparePackageState(direction, state, limits, options, nil); err != nil {
		return nil, err
	}
	return execution, nil
}

func (compiled *Compiled) preparePackageState(direction Direction, state evaluation, limits Limits, options EvaluationContext, provenance *provenanceReadMemo) error {
	isDecode := isPackageDecodeDirection(direction)
	if isDecode {
		if err := compiled.validateWireInputView(state.ctx, direction, state.inputView, limits, compiled.wireContracts[direction]); err != nil {
			return err
		}
	} else {
		version, err := state.readPackageInput([]string{"schemaVersion"})
		if err := compiled.checkPackageVersion(direction, version, err, "/schemaVersion"); err != nil {
			return err
		}
	}
	if direction == EncodeRequest && state.coreRequest == nil {
		if err := validatePackageRawReasoning(state.input); err != nil {
			return err
		}
	}
	if direction == EncodeRequest && compiled.packagePlan.hasCacheProjection {
		if err := compiled.checkCacheDispositions(state, limits, options); err != nil {
			return err
		}
	}
	if direction == EncodeRequest && compiled.packagePlan.hasFieldProjection {
		if err := compiled.checkRequestFieldDispositions(state, limits, options); err != nil {
			return err
		}
	}
	if direction == EncodeRequest && state.coreRequest == nil {
		constraint, err := state.readPackageInput([]string{"parameters", "outputConstraint"})
		if err != nil {
			return err
		}
		if err := validateOutputConstraint(constraint.value); err != nil {
			return err
		}
	}
	state.useEffectInstructions = options.useDocumentInstructions
	return compiled.checkPackageEffects(direction, state, limits, options.Diagnostics, provenance)
}

func (effect compiledSemanticEffect) evaluateConditionPlanned(state *evaluation) (plannedOutput, error) {
	prog := effect.whenCode.executable
	root := effect.whenCode.root
	if !prog.hasRootAddress(root) {
		return plannedOutput{}, fmt.Errorf("mapping has no admitted instruction root")
	}
	prevBindings := state.bindings
	if slots := int(prog.bindingCount(root)); slots != 0 && len(prevBindings) < slots {
		state.bindings = nil
	}
	prog.initializeRoot(root, state)
	out, err := prog.execute(root, state)
	state.bindings = prevBindings
	return out, err
}

func (compiled *Compiled) checkPackageEffects(direction Direction, state evaluation, limits Limits, sink *DiagnosticSink, provenance *provenanceReadMemo) error {
	if err := state.ctx.Err(); err != nil {
		return err
	}
	isDecode := isPackageDecodeDirection(direction)
	var conditions *evaluation
	ensureConditions := func() *evaluation {
		if conditions != nil {
			return conditions
		}
		conditionState := state
		conditionState.budget = &evaluationBudget{limits: limits, stepLimit: limits.Nodes}
		if conditionState.useEffectInstructions {
			conditionState.observeDocument(conditionState.ctx, direction)
		}
		conditions = &conditionState
		return conditions
	}
	var owners []ownerEffectVerdict
	var effectRT *vmRuntime
	defer func() {
		if effectRT != nil {
			vmRuntimePool.Put(effectRT)
		}
	}()
	ownerIndex := 0
	coreEvent, _ := state.coreDocument.(*Event)
	canGuardEvent := coreEvent != nil && state.documentTrace == nil && state.capture == nil && !state.useEffectInstructions
	emptyEventOwners := canGuardEvent && len(coreEvent.Metadata) == 0 && coreEvent.Item == nil && coreEvent.Response == nil && coreEvent.Request == nil
	for _, effect := range compiled.packagePlan.effects[direction] {
		if isRequestProjectionScope(effect.scope) {
			continue // Projection belongs to the overridable conversion rule.
		}
		if effect.whenCode.isBound() {
			if emptyEventOwners && isOwnerEffectScope(effect.scope) {
				ownerIndex++
				continue
			}
			if canGuardEvent && effect.eventGuard.kind != effectGuardNone && effect.eventGuard.isFalseOnEvent(coreEvent) {
				continue
			}
			cond := ensureConditions()
			if isOwnerEffectScope(effect.scope) {
				if cond.coreDocument == nil {
					var err error
					cond.coreDocument, err = cond.readCoreDocument(direction)
					if err != nil {
						return err
					}
				}
				if owners == nil {
					if state.nativeRegions != nil && cond.documentTrace == nil {
						owners = state.nativeRegions.reuseOwnerEffects(limits)
					}
					if owners == nil {
						owners = compiled.evaluateOwnerEffects(direction, *cond, provenance)
						if state.nativeRegions != nil && cond.documentTrace == nil {
							state.nativeRegions.recordOwnerEffects(owners, limits)
						}
					}
				}
				verdict := owners[ownerIndex]
				ownerIndex++
				if !verdict.commit(cond) {
					if err := compiled.checkOwnerEffect(direction, *cond, effect, provenance); err != nil {
						return err
					}
				}
				continue
			}
			if effect.constantFalse || effect.constantTrue {
				condition := effect.whenCode
				bytes := len("true")
				if effect.constantFalse {
					bytes = len("false")
				}
				cond.checkCancellationOnNextStep()
				cond.noteDocumentInstruction()
				err := cond.advance()
				if err == nil {
					entry := condition.executable.bytecode.Entries[condition.root]
					err = condition.executable.checkBuffer(cond, entry.Path, bytes)
				}
				if err != nil {
					return locateMappingError(condition.path(), err)
				}
				if effect.constantFalse {
					continue
				}
			} else {
				if effectRT == nil && cond.documentTrace == nil && cond.capture == nil {
					effectRT = vmRuntimePool.Get().(*vmRuntime)
				}
				isApplicable, err := effect.whenCode.evalBoolWithRuntime(effectRT, *cond)
				if err != nil {
					if te, ok := err.(evalBoolTypeError); ok {
						return compiled.packageEffectError(direction, effect, "semantic effect condition must produce a boolean", te.err)
					}
					return err
				}
				if !isApplicable {
					continue
				}
			}
		}
		if effect.kind == "warn" && sink == nil {
			continue
		}
		if effect.kind == "reject" || effect.kind == "warn" {
			reason := effect.reason
			if effect.reasonProgram.isBound() {
				value, err := effect.reasonProgram.evaluate(*ensureConditions())
				if err != nil {
					return compiled.packageEffectError(direction, effect, "semantic effect diagnostic expression failed", err)
				}
				reason, err = readString(value)
				if err != nil {
					return compiled.packageEffectError(direction, effect, "semantic effect diagnostic must produce a string", err)
				}
			}
			issue := compiled.packageEffectIssue(direction, effect, reason)
			if diagnostic := effect.diagnostic; diagnostic != nil {
				issue.Code, issue.Stage, issue.Suggestion = diagnostic.Code, diagnostic.Stage, diagnostic.Suggestion
			}
			if effect.kind == "reject" {
				return &ConversionError{Issues: []ConversionIssue{issue}}
			}
			issue.Path, issue.Severity, issue.Fidelity = effect.path, SeverityWarning, "preserved"
			sink.Add(issue)
			continue
		}
		pointer := effect.corePointer
		if isDecode {
			pointer = effect.wirePointer
		}
		value, err := state.readPackageInput(pointer)
		if err != nil || value.IsZero() {
			return compiled.packageEffectError(direction, effect, "declared emit input is absent or inaccessible", err)
		}
		if effect.kind == "aggregate" && !isDecode {
			if effect.valueMapping != nil {
				if err := checkHistoryValueInput(state, effect, value); err != nil {
					return compiled.packageEffectError(direction, effect, "value mapping input violates its core owner contract", err)
				}
				continue
			}
			if err := checkPackageAggregateInput(state, value, effect); err != nil {
				return compiled.packageEffectError(direction, effect, "aggregate input violates its core owner contract", err)
			}
		}
	}
	return nil
}

func validatePackageRawReasoning(input Value) error {
	fields, err := coreObjectFields(JSONLeaf(input))
	if err != nil {
		return err
	}
	var reasoning *ReasoningIntent
	// Match struct decoding: aliases select the same field and repeated objects
	// merge into the existing intent. A later value cannot erase an earlier error.
	for _, field := range fields {
		if foldedCoreField(field.key, []string{"reasoning"}) != "reasoning" {
			continue
		}
		if err := field.value.value.Decode(&reasoning); err != nil {
			return err
		}
	}
	return ValidateReasoningIntent(reasoning)
}

func (state evaluation) readPackageInput(pointer []string) (JSONOutput, error) {
	if state.inputReader != nil {
		return state.inputReader(pointer)
	}
	value, err := readValuePointerWithObjectReader(state.input, pointer, state.valueReader, state.objectReader)
	return JSONLeaf(value), err
}

func (compiled *Compiled) finishPackageExecution(ctx context.Context, direction Direction, output Value, limits Limits) error {
	if isPackageDecodeDirection(direction) {
		return compiled.finishPackageCoreOutput(ctx, direction, JSONLeaf(output), requestValueReader(output))
	}
	if compiled.mappings[direction].frameBatch {
		frames, err := readArray(output)
		if err != nil {
			return err
		}
		for _, frame := range frames {
			if err := compiled.validateWireContract(ctx, direction, frame, nil, limits); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if err := compiled.validateWireContract(ctx, direction, output, nil, limits); err != nil {
		return err
	}
	return ctx.Err()
}

func (compiled *Compiled) finishPackageCoreOutput(ctx context.Context, direction Direction, output JSONOutput, reader *valueReader) error {
	if compiled.mappings[direction].isEventBatch {
		items, err := plannedArrayItems(output)
		if err != nil {
			return err
		}
		if len(items) == 0 && !compiled.mappings[direction].canDeferEvents {
			return compiled.packageCoreShapeError(direction, "package event batch must contain at least one core event")
		}
		for index, item := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			version, readErr := readOutputPointer(item, []string{"schemaVersion"}, reader)
			if err := compiled.checkPackageVersion(direction, version, readErr, "/"+strconv.Itoa(index)+"/schemaVersion"); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if isEventDecoder(direction) && plannedJSONType(output) != "object" {
		return compiled.packageCoreShapeError(direction, "package event mapping requires one core event object per wire frame")
	}
	version, err := readOutputPointer(output, []string{"schemaVersion"}, reader)
	if err := compiled.checkPackageVersion(direction, version, err, "/schemaVersion"); err != nil {
		return err
	}
	return ctx.Err()
}

func (compiled *Compiled) packageCoreShapeError(direction Direction, reason string) error {
	return &ConversionError{Issues: []ConversionIssue{{Code: InvalidInput, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "mapping.core", Path: "/", Reason: reason}}}
}

func (compiled *Compiled) checkPackageVersion(direction Direction, output JSONOutput, err error, path string) error {
	version := output.value
	if err == nil && output.node != nil {
		version, err = output.Encode(context.Background())
	}
	if err == nil && compiled.packagePlan.coreVersion == ProtocolCoreVersion && version.raw == "2" {
		return nil
	}
	var number int
	if err == nil {
		err = version.Decode(&number)
	}
	if err != nil || number != compiled.packagePlan.coreVersion {
		return &ConversionError{Cause: err, Issues: []ConversionIssue{{Code: InvalidInput, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "mapping.core", Path: path, Reason: fmt.Sprintf("mapping requires core schemaVersion %d", compiled.packagePlan.coreVersion)}}}
	}
	return nil
}

func (compiled *Compiled) packageEffectError(direction Direction, effect compiledSemanticEffect, reason string, cause error) *ConversionError {
	return &ConversionError{Cause: cause, Issues: []ConversionIssue{compiled.packageEffectIssue(direction, effect, reason)}}
}

func (compiled *Compiled) packageEffectIssue(direction Direction, effect compiledSemanticEffect, reason string) ConversionIssue {
	path := effect.path
	if isPackageDecodeDirection(direction) {
		path = effect.target
	}
	return ConversionIssue{Code: ConversionRejected, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "mapping.effects", Path: path, RuleID: effect.id, Reason: reason, Fidelity: "rejected", Evidence: "protocol-mapping"}
}

// --- package_stream_actions.go ---

type streamActionFrame struct {
	state              *packageStreamValidation
	root               evaluation
	sequence           int64
	hasSequence        bool
	hasCheckedSequence bool
	hasAction          bool
	slots              []Value
	slotBytes          int
	hasStagedSlots     bool
	slotUpdates        []Value
	rt                 *vmRuntime
}

func (state *packageStreamValidation) fieldReader(input evaluation) func(streamField) (Value, error) {
	return func(field streamField) (Value, error) {
		selected := input
		if field.fromRoot {
			selected.input = input.root
		}
		if field.value.isBound() {
			value, err := field.value.evaluate(selected)
			if err != nil {
				return Value{}, state.issue(field.path, "stream field expression failed", err)
			}
			return value, nil
		}
		value, err := readValuePointerWithObjectReader(selected.input, field.pointer, input.valueReader, input.objectReader)
		if err != nil {
			return Value{}, state.issue(field.path, "stream selector cannot read its declared field", err)
		}
		return value, nil
	}
}

func (state *packageStreamValidation) matches(condition runtimeExpression, input evaluation, path string) (bool, error) {
	if !condition.isBound() {
		return true, nil
	}
	value, err := condition.evaluate(input)
	if err != nil {
		return false, state.issue(path, "stream action condition failed", err)
	}
	isApplicable, err := readBoolean(value)
	if err != nil {
		return false, state.issue(path, "stream action condition must produce a boolean", err)
	}
	return isApplicable, nil
}

func (frame *streamActionFrame) matches(action compiledPackageStreamEvent, input evaluation, path string, fields *objectFieldView) (bool, error) {
	condition := action.when
	if !condition.isBound() {
		return true, nil
	}
	if fields != nil && len(action.whenGuard.items) != 0 && input.documentTrace == nil &&
		input.budget.stepLimit-input.budget.steps >= 64 {
		verdict := action.whenGuard.eval(input.input, fields, input.objectReader, input.valueReader)
		if verdict == wireGuardFalse {
			return false, nil
		}
		if verdict == wireGuardTrue && action.whenGuard.exact {
			return true, nil
		}
	}
	if frame.rt == nil && input.documentTrace == nil && input.capture == nil {
		frame.rt = vmRuntimePool.Get().(*vmRuntime)
	}
	isApplicable, err := condition.evalBoolWithRuntime(frame.rt, input)
	if err != nil {
		if te, ok := err.(evalBoolTypeError); ok {
			return false, frame.state.issue(path, "stream action condition must produce a boolean", te.err)
		}
		return false, frame.state.issue(path, "stream action condition failed", err)
	}
	return isApplicable, nil
}

func (frame *streamActionFrame) consume(actions []compiledPackageStreamEvent, input evaluation, path string) error {
	var fields *objectFieldView
	if input.documentTrace == nil && input.objectReader != nil && input.input.IsObject() {
		fields = input.objectReader.fieldsFor(input.input)
		if fields == nil {
			fields, _ = input.objectReader.readFields(input.input, input.valueReader)
		}
	}
	for _, action := range actions {
		input.streamSlots = frame.slots
		if err := input.advance(); err != nil {
			return err
		}
		if action.isAssertion || action.isStateUpdate {
			if err := frame.checkSequence(); err != nil {
				return err
			}
		}
		isApplicable, err := frame.matches(action, input, path+frame.state.contract.discriminator.path, fields)
		if err != nil {
			return err
		}
		if !isApplicable {
			continue
		}
		action = qualifyStreamAction(action, path)
		if action.isAssertion || action.isStateUpdate {
			if frame.state.accepted.isTerminal && !action.canFollowTerminal {
				return frame.state.issue(frame.state.contract.discriminator.path, "validation action arrived after the declared terminal", nil)
			}
			var err error
			if action.isAssertion {
				err = validateWireAssertionsWithRuntime(action.assertions, input, path, frame.state.direction, &frame.rt)
			} else {
				err = frame.stageSlots(action.updates, input)
			}
			if err != nil {
				return err
			}
			frame.hasAction = true
			continue
		}
		read := frame.state.fieldReader(input)
		if action.foreach.path != "" {
			if err := frame.consumeArray(action, input, read); err != nil {
				return err
			}
			frame.hasAction = true
			continue
		}
		if err := frame.state.checkActionPosition(action); err != nil {
			return err
		}
		responseID, err := frame.responseIdentity(action, read)
		if err != nil {
			return err
		}
		if err := frame.checkSequence(); err != nil {
			return err
		}
		if err := frame.state.consumeAction(input.ctx, action, responseID, read, input.valueReader); err != nil {
			return err
		}
		frame.hasAction = true
	}
	return nil
}

func (frame *streamActionFrame) consumeArray(action compiledPackageStreamEvent, input evaluation, read func(streamField) (Value, error)) error {
	value, err := read(action.foreach)
	if err != nil {
		return err
	}
	if value.IsZero() {
		return frame.checkSequence()
	}
	if value.IsNull() {
		return frame.state.issue(action.foreach.path, "stream iteration requires an array", nil)
	}
	items, err := value.readArrayWithin(input.valueReader)
	if err != nil {
		return frame.state.issue(action.foreach.path, "stream iteration requires an array", err)
	}
	for index, item := range items {
		child := input
		child.input, child.item, child.itemIndex = item, item, index
		if action.canBindItem {
			child.bindings[action.itemBinding] = JSONLeaf(item)
		}
		if action.canBindIndex {
			child.bindings[action.indexBinding] = JSONLeaf(coreInteger(int64(index)))
		}
		reader := planObjectReader{root: spanIdentity(item.raw), parent: input.objectReader}
		child.objectReader = &reader
		err := frame.consume(action.actions, child, action.foreach.path+"/"+strconv.Itoa(index))
		reader.releaseItem(err)
		if err != nil {
			return err
		}
	}
	return frame.checkSequence()
}

func (frame *streamActionFrame) responseIdentity(action compiledPackageStreamEvent, read func(streamField) (Value, error)) (string, error) {
	if action.isResponseIndependent {
		return "", nil
	}
	if action.canPrecedeResponse && (action.action == wireFail || action.action == wireCancel) {
		return frame.state.accepted.responseID, nil
	}
	if action.isControl {
		value, err := read(action.responseID)
		if err != nil || value.IsZero() {
			return "", err
		}
		identity, err := frame.state.readIdentityValue(value, action.responseID.path)
		if err != nil {
			return "", err
		}
		if frame.state.accepted.responseID != "" && frame.state.accepted.responseID != identity {
			return "", frame.state.issue(action.responseID.path, "control frame changed the response identity", nil)
		}
		return identity, nil
	}
	return frame.state.readResponseIdentity(action.responseID, read)
}

func (frame *streamActionFrame) checkSequence() error {
	field := frame.state.contract.sequence
	if frame.hasCheckedSequence || field.path == "" {
		return nil
	}
	value, err := frame.state.fieldReader(frame.root)(field)
	if err != nil {
		return err
	}
	if value.IsZero() && frame.state.contract.isSequenceOptional {
		frame.hasCheckedSequence = true
		return nil
	}
	sequence, err := frame.state.readCount(value, field.path)
	if err != nil {
		if frame.state.contract.sequenceDiagnostic == nil {
			return err
		}
		return frame.state.sequenceIssue("stream sequence must be a nonnegative integer", err)
	}
	if frame.state.accepted.hasSequence && sequence <= frame.state.accepted.sequence {
		return frame.state.sequenceIssue("stream sequence must increase strictly", nil)
	}
	frame.sequence, frame.hasSequence = sequence, true
	frame.hasCheckedSequence = true
	return nil
}

func (state *packageStreamValidation) sequenceIssue(reason string, cause error) error {
	if state.contract.sequenceReason != "" {
		reason = state.contract.sequenceReason
	}
	return state.boundaryIssue(state.contract.sequenceDiagnostic, state.contract.sequence.path, reason, cause)
}

func qualifyStreamAction(action compiledPackageStreamEvent, path string) compiledPackageStreamEvent {
	if path == "" {
		return action
	}
	qualify := func(field *streamField) {
		if field.path != "" && !field.fromRoot {
			field.path = path + field.path
		}
	}
	for _, field := range []*streamField{&action.foreach, &action.responseID, &action.key, &action.parent, &action.ordinal, &action.offset, &action.properties, &action.childrenCount, &action.delta, &action.failure} {
		qualify(field)
	}
	if len(action.identities) > 0 {
		selections := make([]compiledEntityIdentitySelection, len(action.identities))
		copy(selections, action.identities)
		for index := range selections {
			qualify(&selections[index].field)
		}
		action.identities = selections
	}
	return action
}

// --- package_stream_array_tracker.go ---

func (expression *expressionOperands) trackStreamArray(state evaluation, key string, input plannedOutput) (plannedOutput, error) {
	items, err := plannedArrayItems(input.output)
	if err != nil {
		return plannedOutput{}, err
	}
	transaction := state.streamTransaction
	base := transaction.primitives()
	channel := streamTrackKey{channel: expression.trackerName, item: key}
	previous, hasPending := transaction.arrayUpdates[channel]
	isNew := false
	if !hasPending {
		var hasPrevious bool
		previous, hasPrevious = base.arrays[channel]
		isNew = !hasPrevious
	}
	next, offset, err := previous.update(state.ctx, items, expression.policy == "snapshot")
	if err != nil {
		return plannedOutput{}, err
	}
	if isNew {
		if err := transaction.reserveTrackChannel(key); err != nil {
			return plannedOutput{}, err
		}
	}
	if transaction.arrayUpdates == nil {
		transaction.arrayUpdates = make(map[streamTrackKey]streamArrayTracker)
	}
	transaction.arrayUpdates[channel] = next
	if offset == 0 {
		return input, nil
	}
	output := JSONArray(items[offset:])
	return plannedOutput{output: output, bytes: normalizedOutputBytes(output)}, nil
}

func (transaction *packageStreamTransaction) commitArrays(base *packageStreamPrimitives) {
	if len(transaction.arrayUpdates) != 0 && base.arrays == nil {
		base.arrays = make(map[streamTrackKey]streamArrayTracker)
	}
	for key, tracker := range transaction.arrayUpdates {
		key.item = base.trackedItems[key.item].key
		base.arrays[key] = tracker
	}
}

// --- package_stream_arrays.go ---

func (state *packageStreamValidation) consumeEntityArray(ctx context.Context, item *wireEntityState, action compiledPackageStreamEvent, value Value, read func(streamField) (Value, error), reader *valueReader) error {
	definition := state.contract.entities[item.definition]
	if item.sealed && (action.action == wireEntityAppend || action.sealsPayload) {
		return state.itemIssue(action, action.delta.path, "array arrived after its completion", nil)
	}
	if action.offset.path != "" {
		position, err := read(action.offset)
		if err != nil {
			return err
		}
		offset, err := state.readCount(position, action.offset.path)
		if err != nil {
			return err
		}
		if offset != int64(len(item.array)) {
			return state.itemIssue(action, action.offset.path, "array position must append after its existing elements", nil)
		}
	}
	if value.IsNull() && !action.isArrayItem {
		if !definition.schema.nullable {
			return state.itemIssue(action, action.delta.path, "array payload cannot be null", nil)
		}
		if action.action != wireEntityAppend && (len(item.array) != 0 || item.isFinished && !item.arrayIsNull) {
			return state.itemIssue(action, action.delta.path, "null snapshot changed an established array", nil)
		}
		if !item.hasArrayValue || action.action != wireEntityAppend {
			item.arrayIsNull = true
		}
		item.hasArrayValue = true
		return state.retainPayloadLocation(item, action)
	}
	var values []Value
	if action.isArrayItem {
		if value.IsZero() {
			return state.itemIssue(action, action.delta.path, "array element is missing", nil)
		}
		values = []Value{value}
	} else {
		var err error
		values, err = value.readArrayWithin(reader)
		if err != nil || !value.IsArray() {
			return state.itemIssue(action, action.delta.path, "array payload requires an array", err)
		}
	}
	offset := 0
	if action.action != wireEntityAppend {
		if item.isFinished && item.arrayIsNull {
			return state.itemIssue(action, action.delta.path, "completed null payload changed to an array", nil)
		}
		var err error
		offset, err = verifyArrayPrefix(ctx, item.array, len(values), 0, func(index int) (Value, error) { return values[index], nil })
		if err != nil {
			return state.itemIssue(action, action.delta.path, "array snapshot changed its established prefix", err)
		}
	}
	if (item.isFinished || item.sealed) && offset != len(values) {
		return state.itemIssue(action, action.delta.path, "completed array acquired additional elements", nil)
	}
	for index, value := range values[offset:] {
		elementPath := action.delta.path
		if !action.isArrayItem {
			elementPath += "/" + strconv.Itoa(offset+index)
		}
		meter := valueTokenMeter{limits: state.limits, domain: "stream", depth: 1, nodes: item.arrayNodes + 2}
		if err := meter.scan(value.raw); err != nil {
			return state.itemIssue(action, action.delta.path, "retained array exceeds its resource limits", err)
		}
		if definition.arrayItems != nil {
			if err := definition.arrayItems.validateShape(ctx, value, elementPath, state.limits, reader); err != nil {
				return state.itemIssue(action, elementPath, "array element violates its declared schema", err)
			}
		}
		if err := state.checkRetainedState(state.identityBytes, state.snapshotBytes+value.Len(), action.delta.path); err != nil {
			return err
		}
		item.array = append(item.array, Value{raw: strings.Clone(value.raw)})
		item.arrayBytes += value.Len()
		item.arrayNodes = meter.nodes - 2
		state.bufferedBytes += value.Len()
	}
	if action.action != wireEntityAppend || len(values) != 0 || !item.hasArrayValue {
		item.hasArrayValue, item.arrayIsNull = true, false
	}
	return state.retainPayloadLocation(item, action)
}

func (state *packageStreamValidation) verifyEntityChildren(item *wireEntityState, action compiledPackageStreamEvent) error {
	for _, namespace := range action.verifiedChildren {
		for _, child := range item.children[namespace] {
			if child.verifiedFrame != state.frameNumber {
				return state.itemIssue(action, action.key.path, "entity snapshot omitted a registered child collection", nil)
			}
		}
	}
	return nil
}

// --- package_stream_buffer.go ---

type streamBuffer struct {
	fragments                         []Value
	arrayFragments                    []JSONOutput
	textTail                          strings.Builder
	snapshot                          JSONOutput
	length, bytes, nodes, outputBytes int
}

type pendingStreamBuffer struct {
	previous                          *streamBuffer
	fragments                         []Value
	arrayFragments                    []JSONOutput
	snapshot                          JSONOutput
	length, bytes, nodes, outputBytes int
	isText, isReleased                bool
}

func (expression *expressionOperands) openStreamBuffer(state evaluation, selected plannedOutput) (*pendingStreamBuffer, plannedOutput, error) {
	key, err := readPlannedString(selected.output)
	if err != nil || key == "" {
		return nil, plannedOutput{}, streamIssue(InvalidAssociation, "/buffer", "buffer requires a nonempty item identity")
	}
	transaction := state.streamTransaction
	base := transaction.primitives()
	channel := streamTrackKey{channel: expression.op + ":" + expression.trackerName, item: key}
	pending := transaction.bufferUpdates[channel]
	if pending == nil || pending.isReleased {
		previous := base.buffers[channel]
		if pending != nil {
			previous = nil
		}
		operation := expression.operation
		if previous == nil && operation != "append" && operation != "snapshot" {
			return nil, plannedOutput{}, streamIssue(InvalidAssociation, "/buffer", "buffer operation requires an initialized item")
		}
		pending = &pendingStreamBuffer{previous: previous, isText: expression.op == "buffer_text"}
		if previous != nil {
			pending.snapshot, pending.length, pending.bytes = previous.snapshot, previous.length, previous.bytes
			pending.nodes, pending.outputBytes = previous.nodes, previous.outputBytes
		} else if err := transaction.reserveTrackChannel(key); err != nil {
			return nil, plannedOutput{}, err
		}
		if transaction.bufferUpdates == nil {
			transaction.bufferUpdates = make(map[streamTrackKey]*pendingStreamBuffer)
		}
		transaction.bufferUpdates[channel] = pending
	}
	switch expression.operation {
	case "length":
		return nil, plannedLeaf(coreInteger(int64(pending.length))), nil
	case "release":
		transaction.bufferByteDelta -= pending.bytes
		transaction.releaseTrackChannel(key)
		pending.isReleased = true
		pending.fragments, pending.arrayFragments, pending.snapshot = nil, nil, JSONOutput{}
		return nil, plannedOutput{}, nil
	case "read":
		output, err := pending.read(state)
		return nil, output, err
	case "append", "snapshot":
		return pending, plannedOutput{}, nil
	}
	panic("uncompiled buffer operation")
}

func (expression *expressionOperands) finishStreamBuffer(state evaluation, pending *pendingStreamBuffer, value plannedOutput) (plannedOutput, error) {
	if pending.isText {
		return pending.appendText(state, value.output, expression.operation == "snapshot")
	}
	return pending.appendArray(state, value.output, expression.operation == "snapshot")
}

func (pending *pendingStreamBuffer) eachArrayFragment(ctx context.Context, visit func(JSONOutput) error) error {
	if pending.previous != nil {
		for _, value := range pending.previous.arrayFragments {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(value); err != nil {
				return err
			}
		}
	}
	for _, value := range pending.arrayFragments {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(value); err != nil {
			return err
		}
	}
	return nil
}

func (pending *pendingStreamBuffer) eachEncodedText(ctx context.Context, visit func(string) error) error {
	if pending.previous != nil {
		for _, value := range pending.previous.fragments {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(value.raw[1 : len(value.raw)-1]); err != nil {
				return err
			}
		}
		if pending.previous.textTail.Len() != 0 {
			if err := visit(pending.previous.textTail.String()); err != nil {
				return err
			}
		}
	}
	for _, value := range pending.fragments {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(value.raw[1 : len(value.raw)-1]); err != nil {
			return err
		}
	}
	return nil
}

func (pending *pendingStreamBuffer) appendText(state evaluation, output JSONOutput, isSnapshot bool) (plannedOutput, error) {
	text, err := readPlannedString(output)
	if err != nil {
		return plannedOutput{}, err
	}
	if isSnapshot {
		if err := pending.eachEncodedText(state.ctx, func(encoded string) error {
			prefix, err := readString(Value{raw: `"` + encoded + `"`})
			if err != nil {
				return err
			}
			if !strings.HasPrefix(text, prefix) {
				return streamIssue(UpstreamContractViolation, "/buffer", "text snapshot changed the retained prefix")
			}
			text = text[len(prefix):]
			return nil
		}); err != nil {
			return plannedOutput{}, err
		}
	}
	value := StringValue(text)
	if text == "" {
		return plannedLeaf(value), nil
	}
	bytes := value.Len() - 2
	if err := state.streamTransaction.checkRetainedBytes(bytes); err != nil {
		return plannedOutput{}, err
	}
	pending.fragments = append(pending.fragments, value)
	pending.length += len(text)
	pending.bytes += bytes
	pending.snapshot = JSONOutput{}
	state.streamTransaction.bufferByteDelta += bytes
	return plannedLeaf(value), nil
}

func (pending *pendingStreamBuffer) appendArray(state evaluation, output JSONOutput, isSnapshot bool) (plannedOutput, error) {
	items, err := plannedArrayItems(output)
	if err != nil {
		return plannedOutput{}, err
	}
	offset := 0
	if isSnapshot {
		if pending.previous != nil {
			offset, err = verifyRegionalArrayPrefix(state.ctx, pending.previous.arrayFragments, items, offset)
			if err != nil {
				return plannedOutput{}, err
			}
		}
		offset, err = verifyRegionalArrayPrefix(state.ctx, pending.arrayFragments, items, offset)
		if err != nil {
			return plannedOutput{}, err
		}
	}
	added := make([]JSONOutput, 0, len(items)-offset)
	for _, item := range items[offset:] {
		meter := valueTokenMeter{limits: state.budget.limits, domain: "stream_buffer", depth: 1, nodes: pending.nodes + 2}
		var fragment JSONOutput
		var size int
		if hasRetainedStreamValue(item) {
			fragment, err = ownStreamValue(&state, item, false)
			if err != nil {
				return plannedOutput{}, err
			}
			size = normalizedOutputBytes(fragment)
			err = meter.visitOutput(fragment)
		} else {
			var value Value
			value, err = item.Encode(state.ctx)
			if err == nil {
				err = meter.scan(value.raw)
				if item.node == nil {
					value.raw = state.cloneOwnedSpan(value.raw)
				}
				fragment, size = JSONLeaf(value), value.Len()
			}
		}
		if err != nil {
			return plannedOutput{}, err
		}
		if err := state.streamTransaction.checkRetainedBytes(size); err != nil {
			return plannedOutput{}, err
		}
		pending.arrayFragments = append(pending.arrayFragments, fragment)
		pending.length++
		pending.bytes += size
		pending.nodes = meter.nodes - 2
		pending.outputBytes += normalizedOutputBytes(fragment)
		state.streamTransaction.bufferByteDelta += size
		added = append(added, fragment)
	}
	if len(added) != 0 {
		pending.snapshot = JSONOutput{}
	}
	result := JSONOutput{node: &jsonOutputNode{items: added}}
	return plannedOutput{output: result, bytes: normalizedOutputBytes(result)}, nil
}

func verifyRegionalArrayPrefix(ctx context.Context, expected, current []JSONOutput, offset int) (int, error) {
	if len(expected) > len(current)-offset {
		return offset, streamIssue(UpstreamContractViolation, "/buffer", "array snapshot removed retained items")
	}
	for _, previous := range expected {
		if err := ctx.Err(); err != nil {
			return offset, err
		}
		next := current[offset]
		if next.IsZero() || !hasRetainedStreamValue(next) && previous.node == nil {
			value, err := next.Encode(ctx)
			if err != nil {
				return offset, err
			}
			next = JSONLeaf(value)
		}
		equal, err := comparePlannedOutputs(previous, next)
		if err != nil {
			return offset, err
		}
		if !equal {
			return offset, streamIssue(UpstreamContractViolation, "/buffer", "array snapshot changed the retained prefix")
		}
		offset++
	}
	return offset, nil
}

func (pending *pendingStreamBuffer) read(state evaluation) (plannedOutput, error) {
	bytes := pending.outputBytes + 2 + max(0, pending.length-1)
	if pending.isText {
		bytes = pending.bytes + 2
	}
	if !pending.snapshot.IsZero() {
		return plannedOutput{output: pending.snapshot, bytes: bytes}, nil
	}
	if pending.isText {
		var text strings.Builder
		text.Grow(bytes)
		text.WriteByte('"')
		if err := pending.eachEncodedText(state.ctx, func(encoded string) error {
			text.WriteString(encoded)
			return nil
		}); err != nil {
			return plannedOutput{}, err
		}
		text.WriteByte('"')
		pending.snapshot = JSONLeaf(Value{raw: text.String()})
	} else {
		items := make([]JSONOutput, 0, pending.length)
		if err := pending.eachArrayFragment(state.ctx, func(value JSONOutput) error {
			items = append(items, value)
			return nil
		}); err != nil {
			return plannedOutput{}, err
		}
		pending.snapshot = JSONOutput{node: &jsonOutputNode{items: items}}
	}
	return plannedOutput{output: pending.snapshot, bytes: bytes}, nil
}

func (transaction *packageStreamTransaction) releaseTrackChannel(key string) {
	base := transaction.primitives()
	remaining := base.trackedItems[key].channels + transaction.trackChannels[key] - 1
	if remaining < 0 {
		panic("release of an unregistered tracker channel")
	}
	if transaction.trackChannels == nil {
		transaction.trackChannels = make(map[string]int)
	}
	transaction.trackChannels[key]--
	if remaining == 0 {
		transaction.trackedBytes -= len(key)
		if readItemAlias(base.identities.aliases, transaction.aliasUpdates, key) == "" {
			transaction.primitiveItems--
		}
	}
}

func (transaction *packageStreamTransaction) commitBuffers(base *packageStreamPrimitives) {
	if len(transaction.bufferUpdates) == 0 {
		return
	}
	if base.buffers == nil {
		base.buffers = make(map[streamTrackKey]*streamBuffer)
	}
	for key, pending := range transaction.bufferUpdates {
		if pending.isReleased {
			delete(base.buffers, key)
			continue
		}
		buffer := pending.previous
		if buffer == nil {
			buffer = &streamBuffer{}
		}
		key.item = base.trackedItems[key.item].key
		if pending.isText && !pending.snapshot.IsZero() {
			buffer.fragments = []Value{pending.snapshot.value}
			buffer.textTail.Reset()
		} else if pending.isText {
			for _, value := range pending.fragments {
				buffer.textTail.WriteString(value.raw[1 : len(value.raw)-1])
			}
		} else {
			buffer.arrayFragments = append(buffer.arrayFragments, pending.arrayFragments...)
		}
		buffer.snapshot, buffer.length, buffer.bytes = pending.snapshot, pending.length, pending.bytes
		buffer.nodes, buffer.outputBytes = pending.nodes, pending.outputBytes
		base.buffers[key] = buffer
	}
	base.buffered += transaction.bufferByteDelta
}

func compileBufferOperation(expression *compiledExpression) error {
	if !isAssignable(expression.source.result, StringType) {
		return fmt.Errorf("buffer requires a string item key")
	}
	kind := StringType
	if expression.op == "buffer_array" {
		kind = ArrayType
	}
	switch expression.operation {
	case "append", "snapshot":
		if expression.body == nil || !isAssignable(expression.body.result, kind) {
			return fmt.Errorf("buffer update requires a %s body", kind)
		}
		expression.result = kind
	case "read", "release", "length":
		if expression.body != nil {
			return fmt.Errorf("buffer observation cannot declare a body")
		}
		expression.result = kind
		if expression.operation == "length" {
			expression.result = IntegerType
		}
		if expression.operation == "release" {
			expression.result = AnyType
		}
	default:
		return fmt.Errorf("unknown buffer operation %q", expression.operation)
	}
	return nil
}

// --- package_stream_checks.go ---

type compiledWireStateUpdate struct {
	slot    int
	program runtimeExpression
}

func (compiler *packageStreamCompiler) compileCheckAction(spec ProtocolStreamActionSpec, path string) (compiledPackageStreamEvent, error) {
	event := compiledPackageStreamEvent{canFollowTerminal: spec.AfterTerminal}
	if hasStreamEntitySelectors(spec) || spec.ResponseID != "" || spec.Error != "" || spec.Implicit || spec.AllowBeforeStart || spec.ResponseIndependent || spec.FrameClass != "" {
		return event, fmt.Errorf("%s: validation actions cannot declare lifecycle payloads", path)
	}

	if spec.Action == "state_update" {
		if len(spec.Updates) == 0 || len(spec.Assertions) != 0 || compiler.contract.state == nil {
			return event, fmt.Errorf("%s: state_update requires declared slots and nonempty updates without assertions", path)
		}
		for _, name := range sortedKeys(spec.Updates) {
			at := path + "/updates/" + escapePointer(name)
			binding, exists := compiler.scope.stateSlots[name]
			if !exists {
				return event, fmt.Errorf("%s: update requires a declared state slot", at)
			}
			program, err := compiler.expressions.compilePlan(spec.Updates[name], at, compiler.scope, 1)
			if err != nil {
				return event, err
			}
			if !isAssignable(program.expression.result, binding.result) && !(program.expression.result == NullType && binding.schema.Nullable) {
				return event, fmt.Errorf("%s: update result must match its state slot schema", at)
			}
			executable, err := compiler.expressions.compileRuntimeExpression(program)
			if err != nil {
				return event, err
			}
			event.updates = append(event.updates, compiledWireStateUpdate{slot: binding.slot, program: executable})
			compiler.contract.bindingSlots = max(compiler.contract.bindingSlots, program.bindingSlots)
		}
		event.isStateUpdate = true
		return event, nil
	}
	if spec.Updates != nil {
		return event, fmt.Errorf("%s/updates: updates require a state_update action", path)
	}
	if len(spec.Assertions) == 0 {
		return event, fmt.Errorf("%s/assertions: assert requires a nonempty assertion list", path)
	}
	var err error
	event.assertions, err = compileWireAssertionsInScope(spec.Assertions, path+"/assertions", compiler.scope, compiler.expressions, 1)
	if err != nil {
		return event, err
	}
	event.isAssertion = true
	compiler.contract.bindingSlots = max(compiler.contract.bindingSlots, assertionBindingSlots(event.assertions))
	return event, nil
}

func assertionBindingSlots(assertions []compiledWireAssertion) int {
	slots := 0
	for _, assertion := range assertions {
		slots = max(slots, assertionBindingSlots(assertion.group))
		for _, program := range []runtimeExpression{assertion.when, assertion.check, assertion.reasonProgram} {
			slots = max(slots, program.bindingSlots())
		}
		slots = max(slots, assertionBindingSlots(assertion.each))
	}
	return slots
}

func (frame *streamActionFrame) stageSlots(updates []compiledWireStateUpdate, input evaluation) error {
	if cap(frame.slotUpdates) < len(updates) {
		frame.slotUpdates = make([]Value, len(updates))
	} else {
		frame.slotUpdates = frame.slotUpdates[:len(updates)]
	}
	defer clear(frame.slotUpdates)
	bytes := frame.slotBytes
	for index, update := range updates {
		slot := frame.state.contract.state.slots[update.slot]
		output, err := update.program.build(input)
		if err != nil {
			return err
		}
		value, err := retainPackageStateSlot(slot, output.output, frame.slots[update.slot], input)
		if err != nil {
			return err
		}
		frame.slotUpdates[index] = value
		bytes += len(value.raw) - len(frame.slots[update.slot].raw)
	}
	if err := frame.state.checkRetainedStateWithSlots(frame.state.identityBytes, frame.state.snapshotBytes, bytes, "/state"); err != nil {
		return err
	}
	if err := input.ctx.Err(); err != nil {
		return err
	}
	if !frame.hasStagedSlots {
		frame.slots = slices.Clone(frame.slots)
	}
	for index, update := range updates {
		frame.slots[update.slot] = frame.slotUpdates[index]
	}
	frame.slotBytes, frame.hasStagedSlots = bytes, true
	frame.state.pendingSlotBytes = bytes
	frame.state.hasPendingSlots = true
	return nil
}

// --- package_stream_contract.go ---

type streamField struct {
	path     string
	pointer  []string
	value    runtimeExpression
	fromRoot bool
}

type wireFrameClass uint8

const (
	wireFrameOrdinary wireFrameClass = iota
	wireFrameGenerated
	wireFrameAuxiliary
	wireFrameControl
	wireFrameState
)

type wireStreamAction uint8

const (
	wireObserve wireStreamAction = iota
	wireStart
	wireEntityStart
	wireEntityAppend
	wireEntitySnapshot
	wireEntityVerify
	wireEntityFinish
	wireFinish
	wireFail
	wireCancel
)

type compiledWireNamespace struct {
	name           string
	keyType        JSONType
	contiguousKeys bool
	keyPath        string
}
type compiledWireEntity struct {
	name                     string
	namespace                int
	payload                  string
	retainCompletedJSON      bool
	isArray, closeWithParent bool
	childNamespaces          []int
	arrayItems               *wireSchemaPlan
	schema                   *wireSchemaPlan
	parentNamespace          int
	parentEntities           []int
	identities               []compiledWireEntityIdentity
}
type compiledWireEntityIdentity struct {
	name                                          string
	kind                                          JSONType
	requiredAtStart, isRaw, isUnique, allowsEmpty bool
}
type compiledEntityIdentitySelection struct {
	slot  int
	field streamField
}

type compiledPackageStreamContract struct {
	discriminator, responseID, sequence                            streamField
	events                                                         map[string][]compiledPackageStreamEvent
	canInheritResponseID, isResponseIDOptional, isSequenceOptional bool
	sequenceDiagnostic                                             *RejectDiagnostic
	sequenceReason                                                 string
	finishOpenEntities                                             bool
	identities                                                     []compiledStreamIdentity
	namespaces                                                     []compiledWireNamespace
	namespaceSlots                                                 map[string]int
	entities                                                       []compiledWireEntity
	entitySlots                                                    map[string]int
	bindingSlots                                                   int
	state                                                          *compiledPackageState
}
type compiledStreamIdentity struct {
	namespace       int
	field           streamField
	kind            JSONType
	when, key       runtimeExpression
	keyPath         string
	isRaw, isUnique bool
	diagnostic      *RejectDiagnostic
}
type compiledPackageStreamEvent struct {
	action                                                                              wireStreamAction
	frameClass                                                                          wireFrameClass
	entity, namespace, childrenNamespace                                                int
	when                                                                                runtimeExpression
	whenGuard                                                                           wireAssertionGuard
	foreach                                                                             streamField
	actions                                                                             []compiledPackageStreamEvent
	responseID, key, parent, ordinal, offset, properties, childrenCount, delta, failure streamField
	identities                                                                          []compiledEntityIdentitySelection
	isControl, isImplicit, canPrecedeResponse, canFollowTerminal, isResponseIndependent bool
	isArrayItem                                                                         bool
	isJSONValue                                                                         bool
	isPlaceholder                                                                       bool
	itemBinding, indexBinding                                                           int
	canBindItem, canBindIndex                                                           bool
	sealsPayload, requiresSealedPayload, verifiesCompleted                              bool
	verifiedChildren                                                                    []int
	requiredEntities                                                                    []int
	closedNamespaces                                                                    []int
	diagnostic                                                                          *RejectDiagnostic
	assertions                                                                          []compiledWireAssertion
	updates                                                                             []compiledWireStateUpdate
	isAssertion, isStateUpdate                                                          bool
}
type packageStreamCompiler struct {
	contract      *compiledPackageStreamContract
	expressions   *expressionCompiler
	limits        Limits
	actions       map[wireStreamAction]bool
	entityActions map[int]map[wireStreamAction]bool
	actionCount   int
	scope         expressionScope
}

func (expressions *expressionCompiler) compilePackageStreamContract(spec *ProtocolStreamSpec, path string) (*compiledPackageStreamContract, error) {
	if spec == nil {
		return nil, nil
	}
	contract := &compiledPackageStreamContract{events: make(map[string][]compiledPackageStreamEvent, len(spec.Events)),
		canInheritResponseID: spec.InheritResponseID, isResponseIDOptional: spec.OptionalResponseID,
		isSequenceOptional: spec.OptionalSequence, finishOpenEntities: spec.Lifecycle.OpenEntities == "finish",
		namespaceSlots: map[string]int{}, entitySlots: map[string]int{}}
	if spec.Lifecycle.EOF != "require_terminal" || spec.Lifecycle.OpenEntities != "reject" && spec.Lifecycle.OpenEntities != "finish" {
		return nil, fmt.Errorf("%s/lifecycle: requires EOF require_terminal and openEntities reject or finish", path)
	}
	if spec.OptionalSequence && spec.Sequence == "" {
		return nil, fmt.Errorf("%s/optionalSequence: requires a sequence selector", path)
	}
	if spec.SequenceReason != "" && spec.SequenceDiagnostic == nil {
		return nil, fmt.Errorf("%s/sequenceReason: requires a sequence diagnostic", path)
	}
	if spec.SequenceDiagnostic != nil {
		if spec.Sequence == "" {
			return nil, fmt.Errorf("%s/sequenceDiagnostic: requires a sequence selector", path)
		}
		if err := validateBoundaryDiagnostic(*spec.SequenceDiagnostic, path+"/sequenceDiagnostic"); err != nil {
			return nil, err
		}
		copy := *spec.SequenceDiagnostic
		contract.sequenceDiagnostic, contract.sequenceReason = &copy, spec.SequenceReason
	}
	for _, selector := range []struct {
		name, pointer string
		field         *streamField
	}{
		{"discriminator", spec.Discriminator, &contract.discriminator}, {"responseId", spec.ResponseID, &contract.responseID}, {"sequence", spec.Sequence, &contract.sequence}} {
		if selector.name == "sequence" && selector.pointer == "" {
			continue
		}
		field, err := compileStreamField(selector.pointer, path+"/"+selector.name, expressions.limits)
		if err != nil {
			return nil, err
		}
		*selector.field = field
	}
	if len(spec.Events) == 0 || len(spec.Events) > expressions.limits.Nodes {
		return nil, fmt.Errorf("%s/events: requires a nonempty bounded event table", path)
	}
	compiler := packageStreamCompiler{contract: contract, expressions: expressions, limits: expressions.limits, actions: map[wireStreamAction]bool{}, entityActions: map[int]map[wireStreamAction]bool{}, scope: expressionScope{isWireContract: true}}
	var err error
	contract.state, err = compilePackageStateSlots(spec.State, nil, DecodeEvent, path+"/state", expressions, &compiler.scope)
	if err != nil {
		return nil, err
	}
	if err := compiler.compileEntities(spec, path); err != nil {
		return nil, err
	}
	contract.responseID.fromRoot = true
	for _, entry := range []struct {
		name  string
		value *Expression
		field *streamField
	}{
		{"discriminatorValue", spec.DiscriminatorValue, &contract.discriminator}, {"responseIdValue", spec.ResponseIDValue, &contract.responseID}} {
		if err := compiler.compileValue(entry.value, path+"/"+entry.name, entry.field); err != nil {
			return nil, err
		}
	}
	if err := compiler.compileIdentities(spec.Identities, path+"/identities"); err != nil {
		return nil, err
	}
	for _, tag := range sortedKeys(spec.Events) {
		at := path + "/events/" + escapePointer(tag)
		if tag == "" {
			return nil, fmt.Errorf("%s: empty event tag", at)
		}
		contract.events[tag], err = compiler.compileActions(spec.Events[tag], at, 1)
		if err != nil {
			return nil, err
		}
	}
	if err := compiler.checkLifecycle(path); err != nil {
		return nil, err
	}
	return contract, nil
}

func (compiler *packageStreamCompiler) compileValue(value *Expression, path string, field *streamField) error {
	if value == nil {
		return nil
	}
	var err error
	field.value, err = compiler.compileSelector(*value, path, false)
	return err
}

func (compiler *packageStreamCompiler) compileSelector(value Expression, path string, predicate bool) (runtimeExpression, error) {
	plan, err := compiler.expressions.compilePlan(value, path, compiler.scope, 1)
	if err != nil {
		return runtimeExpression{}, err
	}
	if predicate && !isAssignable(plan.expression.result, BooleanType) {
		return runtimeExpression{}, fmt.Errorf("%s: condition must produce a boolean", path)
	}
	compiler.contract.bindingSlots = max(compiler.contract.bindingSlots, plan.bindingSlots)
	return compiler.expressions.compileRuntimeExpression(plan)
}

func (compiler *packageStreamCompiler) compileIdentities(identities []ProtocolStreamIdentitySpec, path string) error {
	if len(identities) > compiler.limits.Nodes {
		return fmt.Errorf("%s: identity declarations exceed the configuration node limit", path)
	}
	seen := make(map[string]bool, len(identities))
	for index, identity := range identities {
		at := fmt.Sprintf("%s/%d", path, index)
		if seen[identity.Path] || identity.Type != StringType && identity.Type != IntegerType {
			return fmt.Errorf("%s: identity fields require distinct paths and string or integer types", at)
		}
		field, err := compileStreamField(identity.Path, at+"/path", compiler.limits)
		if err != nil {
			return err
		}
		condition, err := compiler.compilePredicate(identity.When, at+"/when")
		if err != nil {
			return err
		}
		field.fromRoot = true
		entry := compiledStreamIdentity{field: field, kind: identity.Type, when: condition, isUnique: identity.Unique, namespace: -1}
		if err := compiler.compileIdentitySelection(identity, at, &entry); err != nil {
			return err
		}
		compiler.contract.identities = append(compiler.contract.identities, entry)
		seen[identity.Path] = true
	}
	return nil
}

func (compiler *packageStreamCompiler) compileIdentitySelection(spec ProtocolStreamIdentitySpec, path string, identity *compiledStreamIdentity) error {
	if spec.Comparison != "" && spec.Comparison != "typed" && spec.Comparison != "raw_json" {
		return fmt.Errorf("%s/comparison: requires raw_json or the default typed equality", path)
	}
	identity.isRaw = spec.Comparison == "raw_json"
	if err := compiler.compileValue(spec.Value, path+"/value", &identity.field); err != nil {
		return err
	}
	if spec.Key == nil && (spec.Unique || spec.KeyPath != "" || spec.Namespace != "") {
		return fmt.Errorf("%s: unique, keyPath and namespace require a key expression", path)
	}
	if spec.Namespace != "" {
		var exists bool
		identity.namespace, exists = compiler.contract.namespaceSlots[spec.Namespace]
		if !exists {
			return fmt.Errorf("%s/namespace: unknown entity namespace", path)
		}
	}
	if spec.Key != nil {
		if _, err := compileStreamField(spec.KeyPath, path+"/keyPath", compiler.limits); err != nil {
			return err
		}
		var err error
		identity.key, err = compiler.compileSelector(*spec.Key, path+"/key", false)
		if err != nil {
			return err
		}
		identity.keyPath = spec.KeyPath
	}
	if spec.Diagnostic != nil {
		if err := validateBoundaryDiagnostic(*spec.Diagnostic, path+"/diagnostic"); err != nil {
			return err
		}
		copy := *spec.Diagnostic
		identity.diagnostic = &copy
	}
	return nil
}

func (compiler *packageStreamCompiler) compileSelection(spec *ProtocolStreamValueSpec, path string) (streamField, error) {
	if spec == nil {
		return streamField{}, nil
	}
	field, err := compileStreamField(spec.Path, path+"/path", compiler.limits)
	if err != nil {
		return field, err
	}
	err = compiler.compileValue(spec.Value, path+"/value", &field)
	return field, err
}

func (compiler *packageStreamCompiler) compileActions(entries []ProtocolStreamActionSpec, path string, depth int) ([]compiledPackageStreamEvent, error) {
	compiler.actionCount += len(entries)
	if len(entries) == 0 || compiler.actionCount > compiler.limits.Nodes || depth > compiler.limits.Depth {
		return nil, fmt.Errorf("%s: requires nonempty bounded actions", path)
	}
	actions := make([]compiledPackageStreamEvent, 0, len(entries))
	for index, entry := range entries {
		at := fmt.Sprintf("%s/%d", path, index)
		event := compiledPackageStreamEvent{entity: -1, namespace: -1, childrenNamespace: -1}
		var err error
		if entry.ForEach != "" {
			if entry.Action != "" || hasStreamEntitySelectors(entry) || entry.ResponseID != "" || entry.Error != "" || entry.Implicit || entry.AllowBeforeStart || entry.AfterTerminal || entry.ResponseIndependent || entry.FrameClass != "" || len(entry.Assertions) != 0 || entry.Updates != nil {
				return nil, fmt.Errorf("%s: foreach only declares iteration and nested actions", at)
			}
			event.foreach, err = compileStreamField(entry.ForEach, at+"/foreach", compiler.limits)
			if err == nil {
				previous := compiler.scope
				err = compiler.bindIteration(entry, &event, at)
				if err == nil {
					event.actions, err = compiler.compileActions(entry.Actions, at+"/actions", depth+1)
				}
				compiler.scope = previous
			}
		} else {
			if len(entry.Actions) != 0 || entry.As != "" || entry.IndexAs != "" {
				return nil, fmt.Errorf("%s: nested actions require foreach", at)
			}
			if entry.Action == "assert" || entry.Action == "state_update" {
				event, err = compiler.compileCheckAction(entry, at)
			} else {
				if len(entry.Assertions) != 0 || entry.Updates != nil {
					return nil, fmt.Errorf("%s: assertions and updates require their own actions", at)
				}
				event, err = compiler.compileAction(entry, at)
			}
		}
		if err != nil {
			return nil, err
		}
		event.when, event.whenGuard, err = compiler.compilePredicateWithGuard(entry.When, at+"/when")
		if err != nil {
			return nil, err
		}
		actions = append(actions, event)
	}
	return actions, nil
}

func (compiler *packageStreamCompiler) compileAction(spec ProtocolStreamActionSpec, path string) (compiledPackageStreamEvent, error) {
	event := compiledPackageStreamEvent{entity: -1, namespace: -1, childrenNamespace: -1, responseID: compiler.contract.responseID,
		isImplicit: spec.Implicit, canPrecedeResponse: spec.AllowBeforeStart, canFollowTerminal: spec.AfterTerminal}
	actions := map[string]wireStreamAction{"stream_start": wireStart, "entity_start": wireEntityStart, "entity_append": wireEntityAppend, "entity_snapshot": wireEntitySnapshot, "entity_verify": wireEntityVerify, "entity_finish": wireEntityFinish, "stream_finish": wireFinish, "stream_fail": wireFail, "stream_cancel": wireCancel, "observe": wireObserve, "control": wireObserve}
	var exists bool
	event.action, exists = actions[spec.Action]
	if !exists {
		return event, fmt.Errorf("%s/action: unknown external lifecycle action", path)
	}
	event.isControl = spec.Action == "control"
	event.isResponseIndependent = spec.ResponseIndependent
	if spec.ResponseIndependent && (spec.Action != "observe" || !spec.AllowBeforeStart || spec.FrameClass != "" && spec.FrameClass != "state") {
		return event, fmt.Errorf("%s/responseIndependent: requires an ordinary observation allowed before start", path)
	}

	if event.action >= wireEntityStart && event.action <= wireEntityFinish {
		event.frameClass = wireFrameGenerated
	}
	if spec.FrameClass != "" {
		if event.action != wireObserve {
			return event, fmt.Errorf("%s/frameClass: only observations declare a frame class", path)
		}
		switch spec.FrameClass {
		case "generated":
			event.frameClass = wireFrameGenerated
		case "auxiliary":
			event.frameClass = wireFrameAuxiliary
		case "control":
			event.frameClass = wireFrameControl
		case "state":
			if spec.Action != "observe" {
				return event, fmt.Errorf("%s/frameClass: state requires an observation", path)
			}
			event.frameClass = wireFrameState
		default:
			return event, fmt.Errorf("%s/frameClass: requires generated, auxiliary, state or control", path)
		}
	}

	if spec.Implicit && event.action != wireStart && event.action != wireEntityStart {
		return event, fmt.Errorf("%s/implicit: requires a start action", path)
	}
	if spec.AllowBeforeStart && event.action != wireObserve && event.action != wireFail && event.action != wireCancel {
		return event, fmt.Errorf("%s/allowBeforeStart: only observation or failure may precede start", path)
	}
	if spec.AfterTerminal && event.action != wireObserve {
		return event, fmt.Errorf("%s/afterTerminal: only observation may follow terminal", path)
	}
	if (event.action == wireFail) != (spec.Error != "") {
		return event, fmt.Errorf("%s/error: only stream_fail requires an error selector", path)
	}
	var err error
	if spec.ResponseID != "" {
		event.responseID, err = compileStreamField(spec.ResponseID, path+"/responseId", compiler.limits)
		if err != nil {
			return event, err
		}
	}
	if spec.Error != "" {
		event.failure, err = compileStreamField(spec.Error, path+"/error", compiler.limits)
		if err != nil {
			return event, err
		}
	}
	if err := compiler.compileEntitySelectors(spec, &event, path); err != nil {
		return event, err
	}
	if err := compiler.compileClosedNamespaces(spec, &event, path); err != nil {
		return event, err
	}
	compiler.actions[event.action] = true
	if event.entity >= 0 {
		if event.action == wireEntityVerify || event.verifiesCompleted {
			compiler.contract.entities[event.entity].retainCompletedJSON = true
		}
		if compiler.entityActions[event.entity] == nil {
			compiler.entityActions[event.entity] = map[wireStreamAction]bool{}
		}
		compiler.entityActions[event.entity][event.action] = true
	}
	return event, nil
}

func compileStreamField(pointer, path string, limits Limits) (streamField, error) {
	parts, err := parsePointer(pointer)
	if err != nil {
		return streamField{}, fmt.Errorf("%s: %w", path, err)
	}
	if len(parts) == 0 || len(parts) > limits.Depth {
		return streamField{}, fmt.Errorf("%s: requires a non-root pointer within the depth limit", path)
	}
	return streamField{path: pointer, pointer: parts}, nil
}

// --- package_stream_encode.go ---

func encodePlannedEventFrames(ctx context.Context, compiled *Compiled, direction Direction, event *Event, options EvaluationContext) ([]Value, error) {
	preview := compiled.eventNativePreview(direction, event.Native, options)
	frames, state, err := buildPlannedEventFrames(ctx, compiled, direction, event, options)
	if err != nil {
		return nil, err
	}
	fail := func(err error) ([]Value, error) { return nil, compiled.mappingError(direction, err) }
	if event.Native != nil && compiled.native.Preserve && CanPreserveNative(event.Native.Source, compiled.target(direction, options)) {
		if len(frames) != 1 {
			return fail(fmt.Errorf("native event reconciliation requires one frame; use compound frame replay for unchanged native batches"))
		}
		if state.budget.hasReadOutputStream {
			return fail(streamIssue(UnsupportedNative, "/native", "dynamic output position requires explicit native field ownership"))
		}
		frames[0], err = compiled.preserveMappedNative(ctx, direction, event.Native, frames[0], preview)
		if err != nil {
			return fail(err)
		}
	}
	if err := options.packageTransaction.stage(state, true); err != nil {
		return fail(err)
	}
	return frames, nil
}

func renderPlannedEventFrames(ctx context.Context, compiled *Compiled, direction Direction, event *Event, options EvaluationContext) ([]Value, error) {
	frames, state, err := buildPlannedEventFrames(ctx, compiled, direction, event, options)
	if err == nil && state.budget.hasReadOutputStream {
		return nil, compiled.mappingError(direction, streamIssue(UnsupportedNative, "/native", "dynamic output position requires explicit native field ownership"))
	}
	return frames, err
}

func buildPlannedEventFrames(ctx context.Context, compiled *Compiled, direction Direction, event *Event, options EvaluationContext) ([]Value, evaluation, error) {
	state, limits, _, err := preparePlannedCoreEncoding(ctx, compiled, direction, event, options)
	if err != nil {
		return nil, state, err
	}
	state.observeDocument(ctx, direction)
	fail := func(err error) ([]Value, evaluation, error) { return nil, state, compiled.mappingError(direction, err) }
	if state.acceptsVMTape() {
		tape, arena := borrowVMTape(options.State)
		defer releaseVMTape(tape, arena)
		program := compiled.mappings[direction].executable
		root := bindRuntimeExpression(program, 0)
		if !root.isBound() {
			return fail(fmt.Errorf("wire mapping has no admitted instruction root"))
		}
		tape.initBindings(program, root.root, &state)
		schema := compiled.wireOutputSchema(direction)
		tape.direct = vmDirectWriter{}
		direct := &tape.direct
		direct.initFrameBatch(ctx, tape.buffer, limits, schema, state.cache)
		result, err := program.execRegistersDirect(root.root, &state, false, nil, direct, tape)
		if err != nil {
			if cap(direct.buf) <= vmDirectScratch {
				tape.buffer = direct.buf[:0]
			}
			return fail(err)
		}
		if err := options.packageTransaction.resolveDispositions(); err != nil {
			if cap(direct.buf) <= vmDirectScratch {
				tape.buffer = direct.buf[:0]
			}
			return fail(err)
		}
		var frames []Value
		if result.tag() == vmDirect {
			frames, err = compiled.encodeDirectFrames(ctx, direction, tape, direct, schema, limits)
		} else {
			if cap(direct.buf) <= vmDirectScratch {
				tape.buffer = direct.buf[:0]
			}
			frames, err = compiled.encodeSlotFrames(ctx, direction, tape, result, limits)
		}
		if err != nil {
			return fail(err)
		}
		state.bindings = nil
		return frames, state, nil
	}
	pending, err := buildWireEmission(compiled.mappings[direction], state)
	if err != nil {
		return fail(err)
	}
	if err := options.packageTransaction.resolveDispositions(); err != nil {
		return fail(err)
	}
	output := pending.output
	if pending.frameSequence != nil {
		output = plannedOutput{output: JSONOutput{node: pending.frameSequence}, bytes: pending.frameBytes}
	}
	frames, err := compiled.encodePackageFrameOutput(ctx, direction, output, limits)
	if err != nil {
		return fail(err)
	}
	return frames, state, nil
}

func (compiled *Compiled) encodeDirectFrames(ctx context.Context, direction Direction, tape *vmTape, direct *vmDirectWriter, schema *wireSchemaPlan, limits Limits) ([]Value, error) {
	defer func() {
		if cap(direct.buf) <= vmDirectScratch {
			tape.buffer = direct.buf[:0]
		} else {
			tape.buffer = nil
		}
	}()
	if direct.batchBytes > limits.BufferBytes {
		return nil, resourceFailure("mapping_output", "bytes", limits.BufferBytes, direct.batchBytes)
	}
	if direct.batchMeterErr != nil {
		return nil, direct.batchMeterErr
	}
	frames := make([]Value, len(direct.frames))
	renderer := &tape.renderer
	defer renderer.clear()
	for index := range direct.frames {
		frame := &direct.frames[index]
		if frame.bytes > limits.BufferBytes {
			return nil, resourceFailure("wire", "bytes", limits.BufferBytes, frame.bytes)
		}
		raw := string(direct.buf[frame.start:frame.end])
		if !frame.frameStable {
			raw = compactObservedWireString(raw, nil, EngineRegion{})
		}
		value := Value{raw: raw}
		var proof wireEmissionProof
		if schema != nil {
			proof = wireEmissionProof{
				schema:  schema,
				limits:  limits,
				shape:   frame.forward.valid,
				bytes:   frame.bytes,
				emitted: spanIdentity(value.raw),
			}
			if frame.meterErr == nil {
				proof.resources = &frame.meter
			}
		}
		renderer.view.bind(value)
		if err := compiled.validateWrittenWire(ctx, direction, &renderer.view, limits, proof); err != nil {
			return nil, err
		}
		frames[index] = value
	}
	return frames, nil
}

func (compiled *Compiled) encodeSlotFrames(ctx context.Context, direction Direction, tape *vmTape, result vmVal, limits Limits) ([]Value, error) {
	if result.tag() != vmArray {
		return compiled.encodePackageFrameOutput(ctx, direction, plannedOutput{tape.output(result), result.bytes()}, limits)
	}
	if err := checkOutputResourceBudget(result.bytes(), limits, "mapping_output", func(meter *valueTokenMeter) error {
		return tape.visit(result, meter)
	}); err != nil {
		return nil, err
	}
	group := tape.container(result)
	frames := make([]Value, group.count)
	schema := compiled.wireOutputSchema(direction)
	renderer := &tape.renderer
	defer renderer.clear()
	position := group.first
	for index := range frames {
		item := tape.item(position)
		position = item.next
		if !item.value.isContainer() {
			frame, err := encodePackageFrameItem(ctx, direction, tape.output(item.value), limits, schema, nil)
			if err != nil {
				return nil, err
			}
			renderer.view.bind(frame.value)
			if err := compiled.validateWrittenWire(ctx, direction, &renderer.view, limits, frame.proof); err != nil {
				return nil, err
			}
			frames[index] = frame.value
			continue
		}
		parts := renderer.begin(ctx, schema, limits)
		value, err := tape.write(ctx, item.value, parts, schema)
		if err != nil {
			return nil, err
		}
		if !parts.frameStable {
			value.raw = compactObservedWireString(value.raw, nil, EngineRegion{})
		}
		renderer.view.bind(value)
		if err := compiled.validateWrittenWire(ctx, direction, &renderer.view, limits, parts.wireProof(limits)); err != nil {
			return nil, err
		}
		frames[index] = value
	}
	return frames, nil
}

type slotFrameRenderer struct {
	parts   jsonOutputParts
	meter   valueTokenMeter
	forward wireForwardCheck
	view    inputView
}

func (renderer *slotFrameRenderer) begin(ctx context.Context, schema *wireSchemaPlan, limits Limits) *jsonOutputParts {
	renderer.parts = jsonOutputParts{frameStable: true}
	if schema != nil {
		renderer.meter = valueTokenMeter{limits: limits, domain: "wire"}
		renderer.forward = wireForwardCheck{schema: schema, traversal: wireSchemaTraversal{ctx: ctx}, valid: true}
		renderer.parts.meter, renderer.parts.forward = &renderer.meter, &renderer.forward
	}
	return &renderer.parts
}

func (renderer *slotFrameRenderer) clear() { *renderer = slotFrameRenderer{} }

func (compiled *Compiled) encodePackageFrameOutput(ctx context.Context, direction Direction, output plannedOutput, limits Limits) ([]Value, error) {
	return encodePackageFrameItems(ctx, direction, output, limits, compiled.wireOutputSchema(direction), func(value Value, proof wireEmissionProof) (Value, error) {
		return value, compiled.validateWrittenWire(ctx, direction, newInputView(value), limits, proof)
	})
}

func encodePackageFrameItems[Frame any](ctx context.Context, direction Direction, output plannedOutput, limits Limits, schema *wireSchemaPlan, check func(Value, wireEmissionProof) (Frame, error)) ([]Frame, error) {
	if err := checkPlannedOutputLimits(output, limits, "mapping_output"); err != nil {
		return nil, err
	}
	items, err := plannedArrayItems(output.output)
	if err != nil {
		return nil, err
	}
	return emitPackageFrameItems(ctx, direction, len(items), func(index int) JSONOutput { return items[index] }, limits, schema, check)
}

func emitPackageFrameItems[Frame any](ctx context.Context, direction Direction, count int, itemAt func(int) JSONOutput, limits Limits, schema *wireSchemaPlan, check func(Value, wireEmissionProof) (Frame, error)) ([]Frame, error) {
	frames := make([]Frame, count)
	trace, _ := ctx.Value(materializationTraceKey{}).(*MaterializationTrace)
	for index := range frames {
		item, err := encodePackageFrameItem(ctx, direction, itemAt(index), limits, schema, trace)
		if err != nil {
			return nil, err
		}
		frames[index], err = check(item.value, item.proof)
		if err != nil {
			return nil, err
		}
	}
	return frames, nil
}

type renderedPackageFrame struct {
	value Value
	proof wireEmissionProof
}

func encodePackageFrameItem(ctx context.Context, direction Direction, item JSONOutput, limits Limits, schema *wireSchemaPlan, trace *MaterializationTrace) (renderedPackageFrame, error) {
	var value Value
	var err error
	var meter *valueTokenMeter
	if schema != nil {
		meter = &valueTokenMeter{limits: limits, domain: "wire"}
	}
	region := EngineRegion{Direction: direction, Stage: "wire"}
	parts := jsonOutputParts{meter: meter, forward: newWireForwardCheck(ctx, schema), trace: trace, region: region, frameStable: true}
	if item.node == nil {
		value, err = item.Encode(ctx)
		if err != nil {
			return renderedPackageFrame{}, err
		}
		value.raw = compactObservedWireString(value.raw, trace, region)
		parts.checkSpan(value.raw, schema)
		parts.bytes, parts.emitted = value.Len(), spanIdentity(value.raw)
	} else {
		if err := parts.collectSchema(ctx, item, schema); err != nil {
			return renderedPackageFrame{}, err
		}
		value, err = parts.encode(ctx)
		if err != nil {
			return renderedPackageFrame{}, err
		}
		if !parts.frameStable {
			value.raw = compactObservedWireString(value.raw, trace, region)
		}
	}
	return renderedPackageFrame{value: value, proof: parts.wireProof(limits)}, nil
}

// --- package_stream_finalize.go ---

func hasCurrentEventRead(plan *compiledOutputPlan) bool {
	return readsCurrentEvent(plan, false)
}

func readsCurrentEvent(plan *compiledOutputPlan, isInputBound bool) bool {
	if plan == nil {
		return false
	}
	if plan.expression.op == "read" && (plan.expression.from == "root" || plan.expression.from == "input" && !isInputBound) {
		return true
	}
	if plan.expression.op == "with_input" {
		return readsCurrentEvent(plan.source, isInputBound) || readsCurrentEvent(plan.body, true)
	}
	for _, child := range []*compiledOutputPlan{plan.source, plan.body, plan.when, plan.then, plan.otherwise} {
		if readsCurrentEvent(child, isInputBound) {
			return true
		}
	}
	for _, child := range plan.items {
		if readsCurrentEvent(child, isInputBound) {
			return true
		}
	}
	fields, cases := plan.readCollections()
	for _, field := range fields {
		if readsCurrentEvent(field.expression, isInputBound) {
			return true
		}
	}
	for _, child := range cases {
		if readsCurrentEvent(child, isInputBound) {
			return true
		}
	}
	return false
}

func (compiled *Compiled) finishPackageEvents(ctx context.Context, direction Direction, options EvaluationContext) ([]Value, error) {
	key := executionStateKey{compiled: compiled, direction: direction}
	retained := options.State.packageStates[key]
	if retained == nil {
		return nil, nil
	}
	if retained.scope != options.Scope {
		return nil, streamIssue(ResourceScopeMismatch, "/state", "event state belongs to another stream scope")
	}
	defer options.State.releasePackageState(key)
	finalizer := compiled.mappings[direction].streamFinalizer
	if !finalizer.isBound() || !retained.hasRendered {
		return nil, nil
	}
	if !retained.hasTerminal {
		return nil, streamIssue(UpstreamContractViolation, "/type", "event finalization requires an observed semantic terminal")
	}
	runtime := bindEvaluationRuntime(compiled, direction, options)
	if runtime.outputStream != nil && runtime.outputStream.delivered.isTerminal {
		return nil, nil
	}
	contextValue, err := EncodeValue(options.Values)
	if err != nil {
		return nil, err
	}
	_, limits, work := compiled.mappingLimits(ctx, direction)
	state := evaluation{ctx: ctx, context: contextValue, runtime: runtime, streamSlots: retained.slots,
		streamTransaction: &packageStreamTransaction{owner: options.State, key: key, scope: options.Scope, previous: retained, plan: compiled.mappings[direction].streamState, conversion: options.conversion, diagnostics: options.Diagnostics},
		budget:            &evaluationBudget{limits: work, stepLimit: compiled.limits.Nodes}}
	state.observeDocument(ctx, direction)
	output, err := finalizer.build(state)
	if err != nil {
		return nil, compiled.mappingError(direction, err)
	}
	if err := state.streamTransaction.resolveDispositions(); err != nil {
		return nil, compiled.mappingError(direction, err)
	}
	frames, err := compiled.encodePackageFrameOutput(ctx, direction, output, limits)
	if err != nil {
		return nil, compiled.mappingError(direction, fmt.Errorf("event finalization: %w", err))
	}
	state.streamTransaction.commitDiagnostics()
	return frames, nil
}

// Release discards per-stream execution data after its owner finishes or aborts.
// It does not emit terminal frames or replace FinishEvents and wire validation.
func (state *EvaluationState) Release() {
	if state == nil {
		return
	}
	clear(state.packageStates)
	for _, validation := range state.sourceStreams {
		validation.Release()
	}
	clear(state.sourceStreams)
	state.packageStateItems, state.packageStateBytes = 0, 0
	state.vmArena = nil
	state.retention.release()
}

// --- package_stream_identities.go ---

type streamIdentityBindings struct {
	values map[string]string
	keys   map[string]string
}

func (state *packageStreamValidation) bindIdentities(input evaluation) error {
	read := state.fieldReader(input)
	for index, identity := range state.contract.identities {
		isApplicable, err := state.matches(identity.when, input, identity.field.path)
		if err != nil {
			return err
		}
		if !isApplicable {
			continue
		}
		value, err := read(identity.field)
		if err != nil {
			return err
		}
		// Missing values do not claim a key. Explicit null still fails the
		// declared identity type instead of replacing an established value.
		if value.IsZero() {
			continue
		}
		normalized, err := state.normalizeIdentity(identity, value)
		if err != nil {
			return err
		}
		if identity.key.isBound() {
			if err := state.bindKeyedIdentity(index, identity, normalized, input); err != nil {
				return err
			}
			continue
		}
		if previous := state.identities[index]; previous != "" {
			if previous != normalized {
				return state.boundaryIssue(identity.diagnostic, identity.field.path, "stream identity changed after it was established", nil)
			}
			continue
		}
		if err := state.checkRetainedBytes(state.identityBytes+len(normalized), identity.field.path); err != nil {
			return err
		}
		state.identities[index] = strings.Clone(normalized)
		state.identityBytes += len(normalized)
	}
	return nil
}

func (state *packageStreamValidation) normalizeIdentity(identity compiledStreamIdentity, value Value) (string, error) {
	var normalized string
	if identity.kind == IntegerType {
		count, err := state.readCount(value, identity.field.path)
		if err != nil {
			if identity.diagnostic == nil {
				return "", err
			}
			return "", state.boundaryIssue(identity.diagnostic, identity.field.path, "stream identity must be a nonnegative integer", err)
		}
		normalized = strconv.FormatInt(count, 10)
	} else {
		var err error
		normalized, err = state.readIdentityValue(value, identity.field.path)
		if err != nil {
			if identity.diagnostic == nil {
				return "", err
			}
			return "", state.boundaryIssue(identity.diagnostic, identity.field.path, "stream identity must be a nonempty string", err)
		}
	}
	if identity.isRaw {
		normalized = value.raw
	}
	return normalized, nil
}

func (state *packageStreamValidation) bindKeyedIdentity(index int, identity compiledStreamIdentity, value string, input evaluation) error {
	keyValue, err := identity.key.evaluate(input)
	if err != nil {
		return state.boundaryIssue(identity.diagnostic, identity.keyPath, "stream identity key expression failed", err)
	}
	key, err := state.readIdentityValue(keyValue, identity.keyPath)
	if err != nil {
		return state.boundaryIssue(identity.diagnostic, identity.keyPath, "stream identity key must be a nonempty string", err)
	}
	var bindings streamIdentityBindings
	if state.identityBindings != nil {
		bindings = state.identityBindings[index]
	}
	if previous := bindings.values[key]; previous != "" {
		if previous != value {
			return state.boundaryIssue(identity.diagnostic, identity.field.path, "stream identity changed at its established key", nil)
		}
		return nil
	}
	if identity.isUnique && bindings.keys[value] != "" {
		return state.boundaryIssue(identity.diagnostic, identity.keyPath, "stream identity was reused at another key", nil)
	}
	additional := 1
	if identity.namespace >= 0 && (state.hasIdentityKey(identity.namespace, key) || state.entities[identity.namespace][key] != nil) {
		additional = 0
	}
	if err := state.checkRetainedItems(additional, identity.field.path); err != nil {
		return state.boundaryIssue(identity.diagnostic, identity.field.path, "stream identity bindings exceed the item limit", err)
	}
	bytes := len(key) + len(value)
	if err := state.checkRetainedBytes(state.identityBytes+bytes, identity.field.path); err != nil {
		return state.boundaryIssue(identity.diagnostic, identity.field.path, "stream identity bindings exceed the buffer limit", err)
	}
	if state.identityBindings == nil {
		state.identityBindings = make([]streamIdentityBindings, len(state.contract.identities))
	}
	if bindings.values == nil {
		bindings.values = make(map[string]string)
		if identity.isUnique {
			bindings.keys = make(map[string]string)
		}
	}
	key, value = strings.Clone(key), strings.Clone(value)
	if identity.namespace >= 0 {
		if state.identityKeys == nil {
			state.identityKeys = make([]map[string]bool, len(state.contract.namespaces))
		}
		if state.identityKeys[identity.namespace] == nil {
			state.identityKeys[identity.namespace] = make(map[string]bool)
		}
		state.identityKeys[identity.namespace][key] = true
	}
	bindings.values[key] = value
	if identity.isUnique {
		bindings.keys[value] = key
	}
	state.identityBindings[index] = bindings
	state.identityItems += additional
	state.identityBytes += bytes
	return nil
}

func (state *packageStreamValidation) hasIdentityKey(namespace int, key string) bool {
	return state.identityKeys != nil && state.identityKeys[namespace][key]
}

func (state *packageStreamValidation) boundaryIssue(diagnostic *RejectDiagnostic, path, reason string, cause error) error {
	if diagnostic == nil {
		return state.issue(path, reason, cause)
	}
	direction := state.direction
	if diagnostic.Direction != "" {
		direction = diagnostic.Direction
	}
	if diagnostic.Path != "" {
		path = diagnostic.Path
	}
	return &ConversionError{Cause: cause, Issues: []ConversionIssue{{Code: diagnostic.Code, Severity: SeverityError,
		Protocol: state.target.Protocol, Direction: direction, Stage: diagnostic.Stage, Path: path, Reason: reason, Suggestion: diagnostic.Suggestion}}}
}

// --- package_stream_index.go ---

type compiledPackageIndex struct {
	keyMode, policy, path string
	schema                *wireSchemaPlan
	canRetainSource       bool
}

type packageIndexUpdate struct {
	values    map[string]Value
	additions int
}

func (transaction *packageStreamTransaction) indexSize(slot int) int {
	count := 0
	if transaction.previous != nil {
		count = len(transaction.previous.indexes[slot])
	}
	if transaction.indexUpdates != nil {
		count += transaction.indexUpdates[slot].additions
	}
	return count
}

func compilePackageIndexes(declarations map[string]ProtocolStateIndex, direction Direction, path string, compiler *expressionCompiler, scope *expressionScope) ([]compiledPackageIndex, error) {
	limits := compiler.limits
	if len(declarations) == 0 {
		return nil, nil
	}
	if !isEventDirection(direction) || len(declarations) > limits.Nodes {
		return nil, fmt.Errorf("%s: indexes require an event direction and bounded table count", path)
	}
	indexes := make([]compiledPackageIndex, 0, len(declarations))
	scope.streamIndexes = make(map[string]int, len(declarations))
	for _, name := range sortedKeys(declarations) {
		declaration := declarations[name]
		at := path + "/" + escapePointer(name)
		if declaration.CanRetainSource && !isEventDecoder(direction) {
			return nil, fmt.Errorf("%s/retainSource: source retention requires an event decoder", at)
		}
		if !definitionIdentifier.MatchString(name) || !slices.Contains([]string{"string", "integer", "raw_json"}, declaration.KeyMode) || !slices.Contains([]string{"first", "last", "reject"}, declaration.Policy) {
			return nil, fmt.Errorf("%s: requires an identifier, explicit keyMode and duplicate policy", at)
		}
		schema, err := compiler.compileWireSchemaPlan(&declaration.Schema)
		if err != nil {
			return nil, locateMappingError(at+"/schema", err)
		}
		scope.streamIndexes[name] = len(indexes)
		indexes = append(indexes, compiledPackageIndex{keyMode: declaration.KeyMode, policy: declaration.Policy, path: at, schema: schema, canRetainSource: declaration.CanRetainSource})
	}
	return indexes, nil
}

func (index compiledPackageIndex) key(output JSONOutput) (string, error) {
	switch index.keyMode {
	case "raw_json":
		return rawIndexKey(output)
	case "string":
		return readPlannedString(output)
	case "integer":
		if output.node != nil {
			return "", fmt.Errorf("integer index key requires a nonnegative integer literal")
		}
		value, err := strconv.ParseInt(strings.TrimSpace(output.value.raw), 10, 64)
		if err != nil || value < 0 {
			return "", fmt.Errorf("integer index key requires a nonnegative integer literal")
		}
		return strconv.FormatInt(value, 10), nil
	}
	panic("uncompiled persistent index key mode")
}

func (transaction *packageStreamTransaction) lookupIndex(slot int, key string) (Value, bool) {
	if transaction.indexUpdates != nil {
		if value, exists := transaction.indexUpdates[slot].values[key]; exists {
			return value, true
		}
	}
	if transaction.previous != nil {
		value, exists := transaction.previous.indexes[slot][key]
		return value, exists
	}
	return Value{}, false
}

func (transaction *packageStreamTransaction) recallIndex(slot int, output JSONOutput) (JSONOutput, bool, error) {
	key, err := transaction.plan.indexes[slot].key(output)
	if err != nil {
		return JSONOutput{}, false, err
	}
	value, exists := transaction.lookupIndex(slot, key)
	return transaction.indexOutput(slot, key, value), exists, nil
}

func (transaction *packageStreamTransaction) rememberIndex(state evaluation, slot int, keyOutput, output JSONOutput) error {
	index := transaction.plan.indexes[slot]
	key, err := index.key(keyOutput)
	if err != nil {
		return err
	}
	previous, exists := transaction.lookupIndex(slot, key)
	if exists {
		switch index.policy {
		case "first":
			return nil
		case "reject":
			return fmt.Errorf("duplicate index key")
		}
	}
	var value Value
	var regional JSONOutput
	length := 0
	if !output.IsZero() {
		if !index.canRetainSource && hasRetainedStreamValue(output) {
			regional, err = ownStreamValue(&state, output, index.canRetainSource)
			if err != nil {
				return err
			}
			length = normalizedOutputBytes(regional)
			if err := validateRetainedStreamValue(state.ctx, regional, length, index.schema, index.path, state.budget.limits); err != nil {
				return err
			}
		} else {
			value, err = output.Encode(state.ctx)
			if err != nil {
				return err
			}
			if err := index.schema.validate(state.ctx, value, index.path, state.budget.limits); err != nil {
				return err
			}
			length = len(value.raw)
		}
	}
	previousLength := normalizedOutputBytes(transaction.indexOutput(slot, key, previous))
	items, bytes := transaction.indexItemDelta, transaction.indexByteDelta+length-previousLength
	if !exists {
		items++
		bytes += len(key)
	}
	if err := transaction.checkRetainedItems(items - transaction.indexItemDelta); err != nil {
		return err
	}
	if err := transaction.checkRetainedBytes(bytes - transaction.indexByteDelta); err != nil {
		return err
	}
	if transaction.indexUpdates == nil {
		transaction.indexUpdates = make([]packageIndexUpdate, len(transaction.plan.indexes))
	}
	if transaction.indexUpdates[slot].values == nil {
		transaction.indexUpdates[slot].values = make(map[string]Value)
	}
	// All leaves point into independently owned JSON. Only an explicitly
	// declared source table retains genuine capture tags; Native stays plain.
	value.raw = state.cloneOwnedSpan(value.raw)
	ownedKey := state.cloneOwnedSpan(key)
	if index.canRetainSource && regional.IsZero() {
		regional, err = retainIndexSources(state.ctx, output, value)
		if err != nil {
			return err
		}
	}
	if index.canRetainSource || !regional.IsZero() || previous.IsZero() && exists {
		if transaction.indexSourceUpdates == nil {
			transaction.indexSourceUpdates = make([]map[string]JSONOutput, len(transaction.plan.indexes))
		}
		if transaction.indexSourceUpdates[slot] == nil {
			transaction.indexSourceUpdates[slot] = make(map[string]JSONOutput)
		}
		transaction.indexSourceUpdates[slot][ownedKey] = regional
	}
	transaction.indexUpdates[slot].values[ownedKey] = value
	if !exists {
		transaction.indexUpdates[slot].additions++
	}
	transaction.indexItemDelta, transaction.indexByteDelta = items, bytes
	return nil
}

func (transaction *packageStreamTransaction) commitIndexes() ([]map[string]Value, int, int) {
	var indexes []map[string]Value
	items, bytes := transaction.indexItemDelta, transaction.indexByteDelta
	if transaction.previous != nil {
		indexes = transaction.previous.indexes
		items += transaction.previous.indexItems
		bytes += transaction.previous.indexBytes
	} else if len(transaction.plan.indexes) != 0 {
		indexes = make([]map[string]Value, len(transaction.plan.indexes))
	}
	for slot, update := range transaction.indexUpdates {
		updates := update.values
		if len(updates) == 0 {
			continue
		}
		if indexes[slot] == nil {
			indexes[slot] = make(map[string]Value, len(updates))
		}
		for key, value := range updates {
			indexes[slot][key] = value
		}
	}
	return indexes, items, bytes
}

func (expression *expressionOperands) readStreamIndexValues(state evaluation) (plannedOutput, error) {
	transaction, slot := state.streamTransaction, expression.storageSlot
	var previous map[string]Value
	if transaction.previous != nil {
		previous = transaction.previous.indexes[slot]
	}
	keys := make([]string, 0, len(previous))
	for key := range previous {
		keys = append(keys, key)
	}
	if transaction.indexUpdates != nil {
		for key := range transaction.indexUpdates[slot].values {
			if _, exists := previous[key]; !exists {
				keys = append(keys, key)
			}
		}
	}
	slices.Sort(keys)
	node := &jsonOutputNode{items: make([]JSONOutput, 0, len(keys))}
	bytes := 2
	for _, key := range keys {
		if err := state.advance(); err != nil {
			return plannedOutput{}, err
		}
		value, _ := transaction.lookupIndex(slot, key)
		output := transaction.indexOutput(slot, key, value)
		if output.IsZero() {
			continue
		}
		bytes += appendPlannedItem(node, plannedOutput{output: output, bytes: normalizedOutputBytes(output)}, state.cache)
		if bytes > state.budget.limits.BufferBytes {
			return plannedOutput{}, resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, bytes)
		}
	}
	return plannedOutput{output: JSONOutput{node: node}, bytes: bytes}, nil
}

// --- package_stream_item_contract.go ---

func hasStreamEntitySelectors(spec ProtocolStreamActionSpec) bool {
	return spec.Entity != "" || spec.Namespace != "" || spec.Key != nil || spec.Parent != nil || spec.Ordinal != nil || spec.Offset != nil || len(spec.VerifyChildren) != 0 || spec.Payload != nil || spec.Encoding != "" || len(spec.Identities) != 0 || spec.Properties != nil || spec.ChildrenCount != nil || spec.ChildrenNamespace != "" || spec.SealPayload || spec.RequireSealedPayload || spec.Placeholder || spec.VerifyCompleted || len(spec.RequireVerified) != 0 || len(spec.RequireClosed) != 0 || spec.Diagnostic != nil
}

func (compiler *packageStreamCompiler) compilePredicate(value *Expression, path string) (runtimeExpression, error) {
	if value == nil {
		return runtimeExpression{}, nil
	}
	return compiler.compileSelector(*value, path, true)
}

func (compiler *packageStreamCompiler) compilePredicateWithGuard(value *Expression, path string) (runtimeExpression, wireAssertionGuard, error) {
	if value == nil {
		return runtimeExpression{}, wireAssertionGuard{}, nil
	}
	plan, err := compiler.expressions.compilePlan(*value, path, compiler.scope, 1)
	if err != nil {
		return runtimeExpression{}, wireAssertionGuard{}, err
	}
	if !isAssignable(plan.expression.result, BooleanType) {
		return runtimeExpression{}, wireAssertionGuard{}, fmt.Errorf("%s: condition must produce a boolean", path)
	}
	compiler.contract.bindingSlots = max(compiler.contract.bindingSlots, plan.bindingSlots)
	expr, err := compiler.expressions.compileRuntimeExpression(plan)
	if err != nil {
		return runtimeExpression{}, wireAssertionGuard{}, err
	}
	guard := extractWirePlanGuard(plan)
	if len(guard.items) == 0 {
		guard = extractWireAssertionGuard(value)
	}
	return expr, guard, nil
}

func (compiler *packageStreamCompiler) bindIteration(spec ProtocolStreamActionSpec, event *compiledPackageStreamEvent, path string) error {
	scope := compiler.scope
	scope.bindings = make(map[string]expressionBinding, len(compiler.scope.bindings)+2)
	for name, binding := range compiler.scope.bindings {
		scope.bindings[name] = binding
	}
	for _, binding := range []struct {
		name string
		kind JSONType
		slot *int
		set  *bool
	}{{spec.As, AnyType, &event.itemBinding, &event.canBindItem}, {spec.IndexAs, IntegerType, &event.indexBinding, &event.canBindIndex}} {
		if binding.name == "" {
			continue
		}
		if !definitionIdentifier.MatchString(binding.name) || spec.As != "" && spec.As == spec.IndexAs {
			return fmt.Errorf("%s: iteration bindings require distinct identifiers", path)
		}
		*binding.slot, *binding.set = scope.bindingDepth, true
		scope.bindings[binding.name] = expressionBinding{slot: scope.bindingDepth, result: binding.kind}
		scope.bindingDepth++
	}
	scope.isIteration = true
	compiler.scope = scope
	compiler.contract.bindingSlots = max(compiler.contract.bindingSlots, scope.bindingDepth)
	return nil
}

func (compiler *packageStreamCompiler) compileEntities(spec *ProtocolStreamSpec, path string) error {
	if len(spec.Namespaces)+len(spec.Entities) > compiler.limits.Nodes {
		return fmt.Errorf("%s/entities: declaration count exceeds configuration node limit", path)
	}
	for _, name := range sortedKeys(spec.Namespaces) {
		declaration := spec.Namespaces[name]
		if !definitionIdentifier.MatchString(name) || declaration.KeyType != StringType && declaration.KeyType != IntegerType {
			return fmt.Errorf("%s/namespaces/%s: requires an identifier and string or integer keys", path, name)
		}
		if declaration.ContiguousKeys {
			if declaration.KeyType != IntegerType {
				return fmt.Errorf("%s/namespaces/%s: contiguousKeys requires integer keys", path, name)
			}
			if _, err := parsePointer(declaration.KeyPath); err != nil {
				return fmt.Errorf("%s/namespaces/%s/keyPath: %w", path, name, err)
			}
		} else if declaration.KeyPath != "" {
			return fmt.Errorf("%s/namespaces/%s/keyPath: requires contiguousKeys", path, name)
		}
		compiler.contract.namespaceSlots[name] = len(compiler.contract.namespaces)
		compiler.contract.namespaces = append(compiler.contract.namespaces, compiledWireNamespace{name: name, keyType: declaration.KeyType, contiguousKeys: declaration.ContiguousKeys, keyPath: declaration.KeyPath})
	}
	for _, name := range sortedKeys(spec.Entities) {
		declaration := spec.Entities[name]
		at := path + "/entities/" + escapePointer(name)
		namespace, ok := compiler.contract.namespaceSlots[declaration.Namespace]
		if !definitionIdentifier.MatchString(name) || !ok {
			return fmt.Errorf("%s: requires a name and declared namespace", at)
		}
		if declaration.Payload != "none" && declaration.Payload != "text" && declaration.Payload != "json" {
			return fmt.Errorf("%s/payload: requires none, text or json", at)
		}
		if declaration.PayloadSchema != nil && declaration.Payload != "json" {
			return fmt.Errorf("%s/payloadSchema: only json entities have a completion schema", at)
		}
		entity := compiledWireEntity{name: name, namespace: namespace, payload: declaration.Payload, parentNamespace: -1, closeWithParent: declaration.CloseWithParent, isArray: declaration.PayloadSchema != nil && declaration.PayloadSchema.Type == ArrayType}
		var err error
		entity.schema, err = compiler.expressions.compileWireSchemaPlan(declaration.PayloadSchema)
		if err != nil {
			return locateMappingError(at+"/payloadSchema", err)
		}
		if entity.isArray {
			entity.arrayItems, err = compiler.expressions.compileWireSchemaPlan(declaration.PayloadSchema.Items)
			if err != nil {
				return locateMappingError(at+"/payloadSchema/items", err)
			}
		}
		if declaration.ParentNamespace != "" {
			entity.parentNamespace, ok = compiler.contract.namespaceSlots[declaration.ParentNamespace]
			if !ok || entity.parentNamespace == namespace {
				return fmt.Errorf("%s/parentNamespace: requires a distinct declared namespace", at)
			}
		}
		if declaration.CloseWithParent && entity.parentNamespace < 0 {
			return fmt.Errorf("%s/closeWithParent: requires a parent namespace", at)
		}
		for _, identityName := range sortedKeys(declaration.Identities) {
			identity := declaration.Identities[identityName]
			if !definitionIdentifier.MatchString(identityName) || identity.Type != StringType && identity.Type != IntegerType || identity.RequiredAt != "start" && identity.RequiredAt != "finish" || identity.Comparison != "" && identity.Comparison != "typed" && identity.Comparison != "raw_json" || identity.AllowEmpty && identity.Type != StringType {
				return fmt.Errorf("%s/identities/%s: invalid identity contract", at, identityName)
			}
			entity.identities = append(entity.identities, compiledWireEntityIdentity{name: identityName, kind: identity.Type, requiredAtStart: identity.RequiredAt == "start", isRaw: identity.Comparison == "raw_json", isUnique: identity.Unique, allowsEmpty: identity.AllowEmpty})
		}
		compiler.contract.entitySlots[name] = len(compiler.contract.entities)
		compiler.contract.entities = append(compiler.contract.entities, entity)
	}
	for _, name := range sortedKeys(spec.Entities) {
		declaration := spec.Entities[name]
		entity := &compiler.contract.entities[compiler.contract.entitySlots[name]]
		for _, parentName := range declaration.ParentEntities {
			slot, exists := compiler.contract.entitySlots[parentName]
			if !exists || entity.parentNamespace < 0 || compiler.contract.entities[slot].namespace != entity.parentNamespace || slices.Contains(entity.parentEntities, slot) {
				return fmt.Errorf("%s/entities/%s/parentEntities: requires distinct entities in its parent namespace", path, name)
			}
			entity.parentEntities = append(entity.parentEntities, slot)
		}
	}
	for parentIndex := range compiler.contract.entities {
		parent := &compiler.contract.entities[parentIndex]
		for _, child := range compiler.contract.entities {
			if child.parentNamespace == parent.namespace && (len(child.parentEntities) == 0 || slices.Contains(child.parentEntities, parentIndex)) && !slices.Contains(parent.childNamespaces, child.namespace) {
				parent.childNamespaces = append(parent.childNamespaces, child.namespace)
			}
		}
	}
	return nil
}

func (compiler *packageStreamCompiler) compileEntitySelectors(spec ProtocolStreamActionSpec, event *compiledPackageStreamEvent, path string) error {
	isEntity := event.action >= wireEntityStart && event.action <= wireEntityFinish
	if isEntity {
		if spec.Key == nil || (spec.Entity == "") == (spec.Namespace == "") {
			return fmt.Errorf("%s: entity actions require key and exactly one entity or namespace", path)
		}
		if spec.Namespace != "" && event.action != wireEntityFinish {
			return fmt.Errorf("%s/namespace: namespace-only lookup requires entity_finish", path)
		}
		var ok bool
		if spec.Entity != "" {
			event.entity, ok = compiler.contract.entitySlots[spec.Entity]
			if ok {
				event.namespace = compiler.contract.entities[event.entity].namespace
			}
		} else {
			event.namespace, ok = compiler.contract.namespaceSlots[spec.Namespace]
		}
		if !ok {
			return fmt.Errorf("%s: unknown entity or namespace", path)
		}
	} else if spec.Entity != "" || spec.Namespace != "" || spec.Key != nil || spec.Parent != nil || spec.Ordinal != nil || spec.Offset != nil || len(spec.VerifyChildren) != 0 || spec.Payload != nil || spec.Encoding != "" || len(spec.Identities) != 0 || spec.Properties != nil || spec.ChildrenCount != nil || spec.SealPayload || spec.RequireSealedPayload || spec.Placeholder || spec.VerifyCompleted {
		return fmt.Errorf("%s: entity selectors require an entity action", path)
	}
	if isEntity && event.entity < 0 && (spec.Parent != nil || spec.Ordinal != nil || spec.Offset != nil || len(spec.VerifyChildren) != 0 || spec.Payload != nil || spec.Properties != nil || spec.ChildrenCount != nil || len(spec.Identities) != 0 || spec.Placeholder || spec.RequireSealedPayload || spec.VerifyCompleted) {
		return fmt.Errorf("%s: namespace finish cannot redefine entity payloads", path)
	}
	if spec.SealPayload && event.action != wireEntitySnapshot || (spec.RequireSealedPayload || spec.VerifyCompleted) && event.action != wireEntityFinish {
		return fmt.Errorf("%s: sealPayload requires snapshot; requireSealedPayload and verifyCompleted require finish", path)
	}
	if spec.Ordinal != nil && spec.Parent == nil {
		return fmt.Errorf("%s/ordinal: requires parent", path)
	}
	if event.entity >= 0 {
		entity := compiler.contract.entities[event.entity]
		if spec.Placeholder && (event.action != wireEntityStart || spec.Implicit || entity.payload != "json" || entity.isArray || spec.Payload == nil) {
			return fmt.Errorf("%s/placeholder: requires an explicit JSON entity start with a non-array payload", path)
		}
		if (spec.Parent != nil) != (entity.parentNamespace >= 0) {
			return fmt.Errorf("%s/parent: must agree with entity parent namespace", path)
		}
		if spec.RequireSealedPayload && entity.payload == "none" {
			return fmt.Errorf("%s/requireSealedPayload: requires an entity with a payload", path)
		}
		if spec.Payload != nil && entity.payload == "none" || (event.action == wireEntityAppend || event.action == wireEntitySnapshot && entity.payload != "none") && spec.Payload == nil {
			return fmt.Errorf("%s/payload: missing or incompatible entity payload", path)
		}
		if entity.isArray && spec.Payload != nil {
			if spec.Encoding != "value" && !(spec.Encoding == "item" && event.action == wireEntityAppend) {
				return fmt.Errorf("%s/encoding: array payloads require value; append also permits item", path)
			}
			event.isJSONValue = true
			event.isArrayItem = spec.Encoding == "item"
		} else if entity.payload == "json" && spec.Payload != nil && event.action != wireEntityAppend {
			if spec.Encoding != "json_text" && spec.Encoding != "value" {
				return fmt.Errorf("%s/encoding: json snapshots require json_text or value", path)
			}
			event.isJSONValue = spec.Encoding == "value"
		} else if spec.Encoding != "" {
			return fmt.Errorf("%s/encoding: encoding belongs to json payloads", path)
		}
		if spec.Offset != nil && (!entity.isArray || event.action != wireEntityAppend) {
			return fmt.Errorf("%s/offset: requires an array append", path)
		}
		if len(spec.VerifyChildren) > 0 && event.action != wireEntityVerify && event.action != wireEntityFinish {
			return fmt.Errorf("%s/verifyChildren: requires entity verification or completion", path)
		}
		for _, name := range spec.VerifyChildren {
			slot, exists := compiler.contract.namespaceSlots[name]
			if !exists || !slices.Contains(entity.childNamespaces, slot) || slices.Contains(event.verifiedChildren, slot) {
				return fmt.Errorf("%s/verifyChildren: requires distinct child namespaces", path)
			}
			event.verifiedChildren = append(event.verifiedChildren, slot)
		}

		for _, name := range sortedKeys(spec.Identities) {
			slot := -1
			for index, identity := range entity.identities {
				if identity.name == name {
					slot = index
					break
				}
			}
			if slot < 0 {
				return fmt.Errorf("%s/identities/%s: undeclared identity", path, name)
			}
			selected := spec.Identities[name]
			field, err := compiler.compileSelection(&selected, path+"/identities/"+escapePointer(name))
			if err != nil {
				return err
			}
			event.identities = append(event.identities, compiledEntityIdentitySelection{slot: slot, field: field})
		}
		if spec.ChildrenCount != nil {
			children := map[int]bool{}
			for _, child := range compiler.contract.entities {
				if child.parentNamespace == entity.namespace {
					children[child.namespace] = true
				}
			}
			if spec.ChildrenNamespace != "" {
				var ok bool
				event.childrenNamespace, ok = compiler.contract.namespaceSlots[spec.ChildrenNamespace]
				if !ok || !children[event.childrenNamespace] {
					return fmt.Errorf("%s/childrenNamespace: requires a child namespace", path)
				}
			} else {
				if len(children) != 1 {
					return fmt.Errorf("%s/childrenNamespace: required for multiple child namespaces", path)
				}
				for slot := range children {
					event.childrenNamespace = slot
				}
			}
		} else if spec.ChildrenNamespace != "" {
			return fmt.Errorf("%s/childrenNamespace: requires childrenCount", path)
		}
	}
	for _, selection := range []struct {
		name  string
		spec  *ProtocolStreamValueSpec
		field *streamField
	}{
		{"key", spec.Key, &event.key}, {"parent", spec.Parent, &event.parent}, {"ordinal", spec.Ordinal, &event.ordinal}, {"offset", spec.Offset, &event.offset}, {"payload", spec.Payload, &event.delta}, {"properties", spec.Properties, &event.properties}, {"childrenCount", spec.ChildrenCount, &event.childrenCount}} {
		field, err := compiler.compileSelection(selection.spec, path+"/"+selection.name)
		if err != nil {
			return err
		}
		*selection.field = field
	}
	if len(spec.RequireVerified) > 0 && event.action != wireFinish {
		return fmt.Errorf("%s/requireVerified: requires stream_finish", path)
	}
	seen := map[int]bool{}
	for _, name := range spec.RequireVerified {
		slot, ok := compiler.contract.entitySlots[name]
		if !ok || seen[slot] {
			return fmt.Errorf("%s/requireVerified: requires distinct declared entities", path)
		}
		event.requiredEntities = append(event.requiredEntities, slot)
		seen[slot] = true
	}
	if spec.Diagnostic != nil {
		if err := validateBoundaryDiagnostic(*spec.Diagnostic, path+"/diagnostic"); err != nil {
			return err
		}
		copy := *spec.Diagnostic
		event.diagnostic = &copy
	}
	event.sealsPayload, event.requiresSealedPayload, event.verifiesCompleted = spec.SealPayload, spec.RequireSealedPayload, spec.VerifyCompleted
	event.isPlaceholder = spec.Placeholder
	return nil
}

func (compiler *packageStreamCompiler) compileClosedNamespaces(spec ProtocolStreamActionSpec, event *compiledPackageStreamEvent, path string) error {
	if len(spec.RequireClosed) == 0 {
		return nil
	}
	if event.action != wireObserve {
		return fmt.Errorf("%s/requireClosed: requires an observation", path)
	}
	for _, name := range spec.RequireClosed {
		slot, exists := compiler.contract.namespaceSlots[name]
		if !exists || slices.Contains(event.closedNamespaces, slot) {
			return fmt.Errorf("%s/requireClosed: requires distinct declared namespaces", path)
		}
		event.closedNamespaces = append(event.closedNamespaces, slot)
	}
	return nil
}

// --- package_stream_item_snapshots.go ---

func (state *packageStreamValidation) itemIssue(action compiledPackageStreamEvent, path, reason string, cause error) error {
	return state.boundaryIssue(action.diagnostic, path, reason, cause)
}
func (state *packageStreamValidation) updateEntityRelations(item *wireEntityState, action compiledPackageStreamEvent, isNew bool, read func(streamField) (Value, error)) error {
	if action.parent.path == "" {
		return nil
	}
	definition := state.contract.entities[item.definition]
	parentKey, err := state.entityKey(definition.parentNamespace, action.parent, read)
	if err != nil {
		return err
	}
	parent := state.entities[definition.parentNamespace][parentKey]
	if parent == nil {
		return state.itemIssue(action, action.parent.path, "entity requires a registered parent", nil)
	}
	if len(definition.parentEntities) > 0 && !slices.Contains(definition.parentEntities, parent.definition) {
		return state.itemIssue(action, action.parent.path, "parent entity does not satisfy its declared relation", nil)
	}
	if isNew {
		if parent.isFinished {
			return state.itemIssue(action, action.parent.path, "entity cannot start beneath a completed parent", nil)
		}
		item.parent = parent
	} else if item.parent != parent {
		return state.itemIssue(action, action.parent.path, "entity parent changed", nil)
	}
	if action.ordinal.path == "" {
		return nil
	}
	value, err := read(action.ordinal)
	if err != nil {
		return err
	}
	ordinal, err := state.readCount(value, action.ordinal.path)
	if err != nil {
		return err
	}
	children := parent.children[definition.namespace]
	if isNew {
		if ordinal != int64(len(children)) {
			return state.itemIssue(action, action.ordinal.path, "child must append at its namespace ordinal", nil)
		}
		item.ordinal, item.hasOrdinal = ordinal, true
	} else if !item.hasOrdinal || item.ordinal != ordinal || ordinal >= int64(len(children)) || children[ordinal] != item {
		return state.itemIssue(action, action.ordinal.path, "child snapshot changed its position", nil)
	}
	return nil
}
func (state *packageStreamValidation) checkEntityChildren(item *wireEntityState, action compiledPackageStreamEvent, read func(streamField) (Value, error)) error {
	value, err := read(action.childrenCount)
	if err != nil || value.IsZero() {
		return err
	}
	count, err := state.readCount(value, action.childrenCount.path)
	if err != nil {
		return err
	}
	children := item.children[action.childrenNamespace]
	if count != int64(len(children)) {
		return state.itemIssue(action, action.childrenCount.path, "container snapshot does not match its registered children", nil)
	}
	if action.action != wireEntityStart {
		for _, child := range children {
			if child.verifiedFrame != state.frameNumber {
				return state.itemIssue(action, action.childrenCount.path, "container snapshot omitted a completed child", nil)
			}
		}
	}
	return nil
}
func (state *packageStreamValidation) updateEntityProperties(item *wireEntityState, action compiledPackageStreamEvent, read func(streamField) (Value, error)) error {
	if action.properties.path == "" {
		return nil
	}
	value, err := read(action.properties)
	if err != nil {
		return err
	}
	if value.IsZero() {
		return nil
	}
	properties, err := mergeStreamProperties(item.properties, value, action.action == wireEntityVerify)
	if err != nil {
		return state.itemIssue(action, action.properties.path, "entity properties require an object", err)
	}
	if item.isFinished && !equalValues(properties, item.properties) {
		return state.itemIssue(action, action.properties.path, "completed entity properties changed", nil)
	}
	bytes := len(properties.raw) - len(item.properties.raw)
	if err := state.checkRetainedState(state.identityBytes, state.snapshotBytes+bytes, action.properties.path); err != nil {
		return err
	}
	item.properties = properties
	state.snapshotBytes += bytes
	return nil
}
func mergeStreamProperties(previous, update Value, replace bool) (Value, error) {
	fields, err := update.ReadObject()
	if err != nil {
		return Value{}, err
	}
	if !replace && !previous.IsZero() {
		current, err := previous.ReadObject()
		if err != nil {
			return Value{}, err
		}
		for key, value := range fields {
			current[key] = value
		}
		fields = current
	}
	return EncodeValue(fields)
}

// --- package_stream_items.go ---

type wireEntityState struct {
	definition                 int
	key                        string
	identities                 []string
	identityPaths              []string
	parent                     *wireEntityState
	ordinal                    int64
	hasOrdinal                 bool
	children                   map[int][]*wireEntityState
	properties                 Value
	text                       TextTracker
	array                      []Value
	arrayBytes, arrayNodes     int
	hasArrayValue, arrayIsNull bool
	json                       strings.Builder
	payloadPath                string
	isFinished, sealed         bool
	isPlaceholder              bool
	verifiedFrame              uint64
}

func (state *packageStreamValidation) entityKey(namespace int, field streamField, read func(streamField) (Value, error)) (string, error) {
	if state.contract.namespaces[namespace].keyType == StringType {
		return state.readIdentity(field, read)
	}
	value, err := read(field)
	if err != nil {
		return "", err
	}
	count, err := state.readCount(value, field.path)
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(count, 10), nil
}
func (state *packageStreamValidation) consumeEntity(ctx context.Context, action compiledPackageStreamEvent, read func(streamField) (Value, error), reader *valueReader) error {
	key, err := state.entityKey(action.namespace, action.key, read)
	if err != nil {
		return err
	}
	item := state.entities[action.namespace][key]
	isNew := item == nil
	if action.action == wireEntityStart {
		if !isNew && (!action.isImplicit || item.isFinished || item.definition != action.entity) {
			return state.itemIssue(action, action.key.path, "entity start conflicts with its registered key", nil)
		}
		if isNew {
			additional := 1
			if state.hasIdentityKey(action.namespace, key) {
				additional = 0
			}
			if err := state.checkRetainedItems(additional, action.key.path); err != nil {
				return err
			}
			if err := state.checkRetainedBytes(state.identityBytes+len(key), action.key.path); err != nil {
				return err
			}
			item = &wireEntityState{definition: action.entity, key: strings.Clone(key), isPlaceholder: action.isPlaceholder}
			definition := state.contract.entities[action.entity]
			item.identities = make([]string, len(definition.identities))
			item.identityPaths = make([]string, len(definition.identities))
		}
	} else if isNew {
		return state.itemIssue(action, action.key.path, "entity action requires a preceding start", nil)
	}
	if action.entity >= 0 && item.definition != action.entity {
		return state.itemIssue(action, action.key.path, "entity action does not match its registered type", nil)
	}
	if action.action == wireEntityVerify && !item.isFinished {
		return state.itemIssue(action, action.key.path, "verification requires a completed entity", nil)
	}
	canVerify := action.action == wireEntityVerify || action.action == wireEntityFinish && action.verifiesCompleted
	if item.isFinished && !canVerify {
		return state.itemIssue(action, action.key.path, "entity received an action after completion", nil)
	}
	if action.requiresSealedPayload && !item.sealed {
		return state.itemIssue(action, action.key.path, "entity completion requires a sealed payload", nil)
	}
	if err := state.bindEntityIdentities(item, action, isNew, read); err != nil {
		return err
	}
	if err := state.updateEntityRelations(item, action, isNew, read); err != nil {
		return err
	}
	if err := state.updateEntityProperties(item, action, read); err != nil {
		return err
	}
	if action.delta.path != "" {
		if err := state.consumeEntityPayload(ctx, item, action, read, reader); err != nil {
			return err
		}
	}
	if action.childrenCount.path != "" {
		if err := state.checkEntityChildren(item, action, read); err != nil {
			return err
		}
	}
	if err := state.verifyEntityChildren(item, action); err != nil {
		return err
	}
	if isNew {
		if state.hasIdentityKey(action.namespace, key) {
			state.identityItems--
		}
		if state.entities[action.namespace] == nil {
			state.entities[action.namespace] = map[string]*wireEntityState{}
		}
		state.entities[action.namespace][item.key] = item
		state.entityOrder = append(state.entityOrder, item)
		state.entityCount++
		state.openItems++
		state.identityBytes += len(item.key)
		if item.parent != nil {
			if item.parent.children == nil {
				item.parent.children = map[int][]*wireEntityState{}
			}
			item.parent.children[action.namespace] = append(item.parent.children[action.namespace], item)
		}
		if state.contract.namespaces[action.namespace].keyType == IntegerType {
			index, _ := strconv.ParseInt(key, 10, 64)
			state.accepted.maxItemIndex = max(state.accepted.maxItemIndex, index)
			state.accepted.hasItemIndex = true
		}
	}
	if action.action == wireEntityFinish && !item.isFinished {
		if err := state.finishEntity(ctx, item, action); err != nil {
			return err
		}
	}
	if action.action == wireEntityFinish || action.action == wireEntityVerify {
		item.verifiedFrame = state.frameNumber
	}
	if action.sealsPayload {
		item.sealed = true
	}
	return nil
}

func (state *packageStreamValidation) bindEntityIdentities(item *wireEntityState, action compiledPackageStreamEvent, isNew bool, read func(streamField) (Value, error)) error {
	definition := state.contract.entities[item.definition]
	for _, selection := range action.identities {
		identity := definition.identities[selection.slot]
		if item.identityPaths[selection.slot] == "" {
			if err := state.checkRetainedBytes(state.identityBytes+len(selection.field.path), selection.field.path); err != nil {
				return err
			}
			item.identityPaths[selection.slot] = strings.Clone(selection.field.path)
			state.identityBytes += len(selection.field.path)
		}
		value, err := read(selection.field)
		if err != nil {
			return err
		}
		if value.IsZero() {
			continue
		}
		if identity.allowsEmpty && value.IsString("") {
			continue
		}
		normalized, err := state.normalizeIdentity(compiledStreamIdentity{kind: identity.kind, isRaw: identity.isRaw, field: selection.field}, value)
		if err != nil {
			return err
		}
		previous := item.identities[selection.slot]
		if previous != "" {
			if previous != normalized {
				return state.itemIssue(action, selection.field.path, "entity identity changed", nil)
			}
			continue
		}
		if item.isFinished {
			return state.itemIssue(action, selection.field.path, "completed entity acquired a new identity", nil)
		}
		if err := state.checkRetainedBytes(state.identityBytes+len(normalized), selection.field.path); err != nil {
			return err
		}
		owned := strings.Clone(normalized)
		if identity.isUnique {
			tableKey := strconv.Itoa(definition.namespace) + ":" + identity.name
			if state.entityIdentityKeys == nil {
				state.entityIdentityKeys = map[string]map[string]*wireEntityState{}
			}
			table := state.entityIdentityKeys[tableKey]
			if owner := table[normalized]; owner != nil && owner != item {
				return state.itemIssue(action, selection.field.path, "entity identity was reused at another key", nil)
			}
			if table == nil {
				table = map[string]*wireEntityState{}
				state.entityIdentityKeys[tableKey] = table
			}
			table[owned] = item
		}
		item.identities[selection.slot] = owned
		state.identityBytes += len(normalized)
	}
	if isNew {
		for slot, identity := range definition.identities {
			if identity.requiredAtStart && item.identities[slot] == "" {
				return state.itemIssue(action, entityIdentityPath(action, slot), "entity start requires its declared identity", nil)
			}
		}
	}
	return nil
}
func entityIdentityPath(action compiledPackageStreamEvent, slot int) string {
	for _, selection := range action.identities {
		if selection.slot == slot {
			return selection.field.path
		}
	}
	return action.key.path
}

func (state *packageStreamValidation) consumeEntityPayload(ctx context.Context, item *wireEntityState, action compiledPackageStreamEvent, read func(streamField) (Value, error), reader *valueReader) error {
	definition := state.contract.entities[item.definition]
	value, err := read(action.delta)
	if err != nil {
		return err
	}
	if definition.isArray {
		return state.consumeEntityArray(ctx, item, action, value, read, reader)
	}
	var text string
	if definition.payload == "json" && action.isJSONValue {
		if value.IsZero() {
			return state.itemIssue(action, action.delta.path, "JSON snapshot is missing", nil)
		}
		text = value.raw
	} else {
		text, err = readString(value)
		if err != nil {
			return state.itemIssue(action, action.delta.path, "entity payload requires a string", err)
		}
	}
	if item.sealed && (action.action == wireEntityAppend || action.sealsPayload) {
		return state.itemIssue(action, action.delta.path, "payload arrived after it was sealed", nil)
	}
	if definition.payload == "text" {
		if action.action == wireEntityAppend {
			item.text.Append(text)
		} else {
			suffix, err := item.text.SnapshotSuffix(text)
			if err != nil || (item.isFinished || item.sealed) && suffix != "" {
				return state.itemIssue(action, action.delta.path, "entity snapshot changed its established content", err)
			}
			item.text.Append(suffix)
		}
	} else if err := state.consumeEntityJSON(ctx, item, action, text); err != nil {
		return err
	}
	return state.retainPayloadLocation(item, action)
}

func (state *packageStreamValidation) consumeEntityJSON(ctx context.Context, item *wireEntityState, action compiledPackageStreamEvent, text string) error {
	suffix, previous := text, item.json.String()
	// A placeholder completes an idle entity but does not constrain later input.
	replacesPlaceholder := item.isPlaceholder && action.action != wireEntityStart && (action.action != wireEntityAppend || text != "")
	if replacesPlaceholder {
		previous = ""
	}
	if action.action != wireEntityAppend {
		parsed, err := ParseValue([]byte(text))
		if err != nil {
			return state.itemIssue(action, action.delta.path, "entity snapshot contains invalid JSON", err)
		}
		if action.isPlaceholder && parsed.IsArray() {
			return state.itemIssue(action, action.delta.path, "JSON placeholder cannot be an array", nil)
		}
		definition := state.contract.entities[item.definition]
		if err := definition.schema.validate(ctx, parsed, action.delta.path, state.limits); err != nil {
			return state.itemIssue(action, action.delta.path, "entity snapshot violates its payload schema", err)
		}
		suffix, err = JSONToolSnapshotSuffix(previous, text)
		if err != nil {
			return state.itemIssue(action, action.delta.path, "JSON snapshot changed established content", err)
		}
	}
	if (item.sealed || item.isFinished) && suffix != "" {
		return state.itemIssue(action, action.delta.path, "JSON payload changed after it was sealed", nil)
	}
	addedBytes := len(suffix)
	if replacesPlaceholder {
		addedBytes -= item.json.Len()
	}
	if err := state.checkRetainedState(state.identityBytes, state.snapshotBytes+addedBytes, action.delta.path); err != nil {
		return err
	}
	if replacesPlaceholder {
		state.bufferedBytes -= item.json.Len()
		item.json.Reset()
		item.isPlaceholder = false
	}
	item.json.WriteString(suffix)
	state.bufferedBytes += len(suffix)
	return nil
}

func (state *packageStreamValidation) retainPayloadLocation(item *wireEntityState, action compiledPackageStreamEvent) error {
	pathBytes := len(action.delta.path) - len(item.payloadPath)
	if err := state.checkRetainedBytes(state.identityBytes+pathBytes, action.delta.path); err != nil {
		return err
	}
	item.payloadPath = strings.Clone(action.delta.path)
	state.identityBytes += pathBytes
	return nil
}
func (state *packageStreamValidation) finishEntity(ctx context.Context, item *wireEntityState, action compiledPackageStreamEvent) error {
	definition := state.contract.entities[item.definition]
	for slot := range definition.identities {
		if item.identities[slot] == "" {
			path := item.identityPaths[slot]
			if path == "" {
				path = entityIdentityPath(action, slot)
			}
			return state.itemIssue(action, path, "entity completion requires its declared identity", nil)
		}
	}
	if definition.isArray {
		if !item.hasArrayValue {
			return state.itemIssue(action, item.payloadLocation(action), "completed array requires an observed value", nil)
		}
		if len(definition.schema.enum) > 0 {
			value := Value{raw: "null"}
			if !item.arrayIsNull {
				var err error
				value, err = EncodeValue(item.array)
				if err != nil {
					return err
				}
			}
			if err := definition.schema.validate(ctx, value, item.payloadLocation(action), state.limits); err != nil {
				return state.itemIssue(action, item.payloadLocation(action), "completed array violates its payload schema", err)
			}
		}
		if !definition.retainCompletedJSON {
			state.bufferedBytes -= item.arrayBytes
			item.array = nil
			item.arrayBytes, item.arrayNodes = 0, 0
		}
	} else if definition.payload == "json" {
		value, err := ParseValue([]byte(item.json.String()))
		if err != nil {
			return state.itemIssue(action, item.payloadLocation(action), "completed entity requires valid JSON", err)
		}
		if err := definition.schema.validate(ctx, value, item.payloadLocation(action), state.limits); err != nil {
			return state.itemIssue(action, item.payloadLocation(action), "completed entity violates its payload schema", err)
		}
		if !definition.retainCompletedJSON {
			state.bufferedBytes -= item.json.Len()
			item.json.Reset()
		}
	}
	for _, namespace := range definition.childNamespaces {
		for _, child := range item.children[namespace] {
			if child.isFinished {
				continue
			}
			if !state.contract.entities[child.definition].closeWithParent {
				return state.itemIssue(action, action.key.path, "container finished before its children", nil)
			}
			if err := state.finishEntity(ctx, child, action); err != nil {
				return err
			}
		}
	}

	item.isFinished = true
	state.openItems--
	return nil
}
func (item *wireEntityState) payloadLocation(action compiledPackageStreamEvent) string {
	if item.payloadPath != "" {
		return item.payloadPath
	}
	return action.key.path
}
func (state *packageStreamValidation) finishEntities(ctx context.Context, action compiledPackageStreamEvent) error {
	if err := state.checkContiguousNamespaces(ctx, action); err != nil {
		return err
	}
	for _, item := range state.entityOrder {
		for _, required := range action.requiredEntities {
			if item.definition == required && item.verifiedFrame != state.frameNumber {
				return state.itemIssue(action, state.contract.discriminator.path, "terminal snapshot omitted a registered entity", nil)
			}
		}
	}
	if state.openItems != 0 && !state.contract.finishOpenEntities {
		return state.itemIssue(action, state.contract.discriminator.path, "stream finished before its entities", nil)
	}
	// Parents are registered before children. Complete children first without sorting.
	for index := len(state.entityOrder) - 1; index >= 0; index-- {
		item := state.entityOrder[index]
		if !item.isFinished {
			if err := state.finishEntity(ctx, item, action); err != nil {
				return err
			}
		}
	}
	return nil
}

func (state *packageStreamValidation) checkContiguousNamespaces(ctx context.Context, action compiledPackageStreamEvent) error {
	for slot, namespace := range state.contract.namespaces {
		if !namespace.contiguousKeys {
			continue
		}
		entities := state.entities[slot]
		for index := range len(entities) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entities[strconv.Itoa(index)] == nil {
				return state.itemIssue(action, namespace.keyPath, "completed namespace requires contiguous integer keys from zero", nil)
			}
		}
	}
	return nil
}

func (state *packageStreamValidation) checkClosedNamespaces(ctx context.Context, action compiledPackageStreamEvent) error {
	for _, slot := range action.closedNamespaces {
		for _, entity := range state.entities[slot] {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !entity.isFinished {
				return state.itemIssue(action, state.contract.discriminator.path, "observation requires completed entities", nil)
			}
		}
	}
	return nil
}

// --- package_stream_kinds.go ---

func (compiler *packageStreamCompiler) checkLifecycle(path string) error {
	if !compiler.actions[wireStart] || !compiler.actions[wireFinish] && !compiler.actions[wireFail] && !compiler.actions[wireCancel] {
		return fmt.Errorf("%s/events: requires a stream start and terminal action", path)
	}
	for index, entity := range compiler.contract.entities {
		actions := compiler.entityActions[index]
		if !actions[wireEntityStart] {
			return fmt.Errorf("%s/entities/%s: entity has no start action", path, entity.name)
		}
	}
	return nil
}

// --- package_stream_positions.go ---

type streamPositionSpan struct{ local, output, length int64 }

type streamPositionTracker struct {
	length int64
	spans  []streamPositionSpan
}

// Only the last committed span can grow. Stage that growth separately so a
// failed event cannot alter earlier state or copy an ever-growing span prefix.
type pendingStreamPositions struct {
	previous  *streamPositionTracker
	length    int64
	tailDelta int64
	appended  []streamPositionSpan
}

func (pending *pendingStreamPositions) spanCount() int {
	return len(pending.previous.spans) + len(pending.appended)
}

func (pending *pendingStreamPositions) span(index int) streamPositionSpan {
	if index >= len(pending.previous.spans) {
		return pending.appended[index-len(pending.previous.spans)]
	}
	span := pending.previous.spans[index]
	if index == len(pending.previous.spans)-1 {
		span.length += pending.tailDelta
	}
	return span
}

func (pending *pendingStreamPositions) append(output, length int64) bool {
	count := pending.spanCount()
	if count != 0 {
		last := pending.span(count - 1)
		if last.output+last.length == output {
			if len(pending.appended) != 0 {
				pending.appended[len(pending.appended)-1].length += length
			} else {
				pending.tailDelta += length
			}
			pending.length += length
			return false
		}
	}
	pending.appended = append(pending.appended, streamPositionSpan{local: pending.length, output: output, length: length})
	pending.length += length
	return true
}

func (expression *expressionOperands) trackStreamPosition(state evaluation, item string, value plannedOutput) (plannedOutput, error) {
	key := streamTrackKey{channel: expression.trackerName, item: item}
	length, err := readPlannedInteger(value.output)
	if err != nil || length < 0 {
		return plannedOutput{}, streamIssue(InvalidInput, "/length", "position tracking requires a nonnegative integer length")
	}
	transaction := state.streamTransaction
	base := transaction.primitives()
	output, hasPending := transaction.positionEnds[key.channel]
	if !hasPending {
		output = base.positionEnds[key.channel]
	}
	if length > math.MaxInt64-output {
		return plannedOutput{}, streamIssue(LimitExceeded, "/length", "stream position exceeds the integer range")
	}
	// Repeated empty observations do not move an item's origin. The first one
	// records its empty range, which a later annotation can still address.
	if length == 0 && (transaction.positionUpdates[key] != nil || base.positions[key] != nil) {
		return plannedLeaf(coreInteger(output)), nil
	}
	pending := transaction.positionUpdates[key]
	if pending == nil {
		previous := base.positions[key]
		if previous == nil {
			if err := transaction.reserveTrackChannel(key.item); err != nil {
				return plannedOutput{}, err
			}
			previous = &streamPositionTracker{}
		}
		pending = &pendingStreamPositions{previous: previous, length: previous.length}
		if transaction.positionUpdates == nil {
			transaction.positionUpdates = make(map[streamTrackKey]*pendingStreamPositions)
			transaction.positionEnds = make(map[string]int64)
		}
		transaction.positionUpdates[key] = pending
	}
	if pending.append(output, length) {
		transaction.positionItems++
		if err := transaction.checkRetainedItems(0); err != nil {
			return plannedOutput{}, err
		}
	}
	transaction.positionEnds[key.channel] = output + length
	return plannedLeaf(coreInteger(output + length)), nil
}

func (expression *expressionOperands) projectStreamRange(state evaluation, item string, value plannedOutput) (plannedOutput, error) {
	key := streamTrackKey{channel: expression.trackerName, item: item}
	var bounds [2]int64
	for index, field := range []string{"start", "end"} {
		value, err := readOutputPointer(value.output, []string{field}, state.valueReader)
		if err != nil {
			return plannedOutput{}, err
		}
		bounds[index], err = readPlannedInteger(value)
		if err != nil || bounds[index] < 0 {
			return plannedOutput{}, streamIssue(InvalidInput, "/"+field, "range bounds must be nonnegative integers")
		}
	}
	if bounds[0] > bounds[1] {
		return plannedOutput{}, streamIssue(InvalidInput, "/start", "range start exceeds its end")
	}
	transaction := state.streamTransaction
	pending := transaction.positionUpdates[key]
	if pending == nil {
		previous := transaction.primitives().positions[key]
		if previous == nil {
			return plannedOutput{}, streamIssue(InvalidAssociation, "/range", "range has no observed source positions")
		}
		pending = &pendingStreamPositions{previous: previous, length: previous.length}
	}
	index := sort.Search(pending.spanCount(), func(index int) bool {
		span := pending.span(index)
		return span.local+span.length >= bounds[1]
	})
	if index == pending.spanCount() || pending.span(index).local > bounds[0] {
		return plannedOutput{}, streamIssue(UnsupportedCapability, "/range", "range exceeds observed text or crosses another item's output")
	}
	span := pending.span(index)
	offset := span.output - span.local
	output := JSONObject(map[string]JSONOutput{"start": JSONLeaf(coreInteger(bounds[0] + offset)), "end": JSONLeaf(coreInteger(bounds[1] + offset))})
	return plannedOutput{output: output, bytes: normalizedOutputBytes(output)}, nil
}

func (transaction *packageStreamTransaction) commitPositions(base *packageStreamPrimitives) {
	if len(transaction.positionUpdates) == 0 {
		return
	}
	if base.positions == nil {
		base.positions = make(map[streamTrackKey]*streamPositionTracker)
		base.positionEnds = make(map[string]int64)
	}
	for key, pending := range transaction.positionUpdates {
		tracker := pending.previous
		if pending.tailDelta != 0 {
			tracker.spans[len(tracker.spans)-1].length += pending.tailDelta
		}
		tracker.spans = append(tracker.spans, pending.appended...)
		tracker.length = pending.length
		key.item = base.trackedItems[key.item].key
		base.positions[key] = tracker
	}
	for channel, end := range transaction.positionEnds {
		base.positionEnds[channel] = end
	}
	base.positionItems += transaction.positionItems
}

// --- package_stream_primitives.go ---

const streamTrackersPerItem = 8

func (transaction *packageStreamTransaction) reserveTrackChannel(item string) error {
	base := transaction.primitives()
	channels := base.trackedItems[item].channels + transaction.trackChannels[item]
	if channels == 0 {
		if readItemAlias(base.identities.aliases, transaction.aliasUpdates, item) == "" {
			if err := transaction.checkRetainedItems(1); err != nil {
				return err
			}
			transaction.primitiveItems++
		}
		if err := transaction.checkRetainedBytes(len(item)); err != nil {
			return err
		}
		transaction.trackedBytes += len(item)
	}
	if transaction.trackChannels == nil {
		transaction.trackChannels = make(map[string]int)
	}
	transaction.trackChannels[item]++
	return nil
}

// A dynamic tracker identity owns one detached string. Fixed channels refer to
// that same key instead of retaining another copy or the current input frame.
type streamTrackedItem struct {
	key      string
	channels int
}

type packageStreamPrimitives struct {
	items         int
	trackedItems  map[string]streamTrackedItem
	buffers       map[streamTrackKey]*streamBuffer
	buffered      int
	tools         map[streamTrackKey]*streamTrackedTool
	toolCalls     map[streamTrackKey]string
	toolBuffered  int
	texts         map[streamTrackKey]*TextTracker
	arrays        map[streamTrackKey]streamArrayTracker
	positions     map[streamTrackKey]*streamPositionTracker
	positionEnds  map[string]int64
	positionItems int
	identities    *ItemIdentities
	aliasBytes    int
	trackedBytes  int
	toolCallBytes int
}

func (transaction *packageStreamTransaction) primitives() *packageStreamPrimitives {
	if transaction.primitiveBase == nil {
		if transaction.previous != nil {
			transaction.primitiveBase = transaction.previous.primitives
		}
		if transaction.primitiveBase == nil {
			transaction.primitiveBase = &packageStreamPrimitives{identities: NewItemIdentities(transaction.key.compiled.limits.StateItems)}
		}
	}
	return transaction.primitiveBase
}

func (expression *expressionOperands) resolveStreamItem(state evaluation, input plannedOutput) (plannedOutput, error) {
	if plannedJSONType(input.output) != "object" {
		return plannedOutput{}, fmt.Errorf("resolve_item requires an identity object")
	}
	var itemID, callID, parentID Value
	for _, field := range []struct {
		name   string
		target *Value
	}{{"itemId", &itemID}, {"callId", &callID}, {"parentId", &parentID}} {
		value, err := readOutputPointer(input.output, []string{field.name}, state.valueReader)
		if err != nil {
			return plannedOutput{}, err
		}
		if !value.IsZero() && value.node != nil {
			return plannedOutput{}, fmt.Errorf("item identity requires a scalar value")
		}
		*field.target = value.value
	}
	position, err := readOutputPointer(input.output, []string{"index"}, state.valueReader)
	if err != nil {
		return plannedOutput{}, err
	}
	var ordinal *int
	if !position.IsZero() {
		value, err := readPlannedInteger(position)
		if err != nil || value < 0 {
			return plannedOutput{}, streamIssue(InvalidAssociation, "/index", "item index must be a nonnegative integer")
		}
		index := int(value)
		ordinal = &index
	}
	transaction := state.streamTransaction
	base := transaction.primitives()
	key, aliases, err := resolveItemAliases(base.identities.aliases, transaction.aliasUpdates, itemID, callID, ordinal, base.identities.limit)
	if err != nil {
		return plannedOutput{}, err
	}
	if readItemAlias(base.identities.aliases, transaction.aliasUpdates, key) == "" && base.trackedItems[key].channels+transaction.trackChannels[key] == 0 {
		if err := transaction.checkRetainedItems(1); err != nil {
			return plannedOutput{}, err
		}
		transaction.primitiveItems++
	}
	bytes := transaction.aliasBytes
	for _, alias := range aliases.values[:aliases.count] {
		bytes += len(alias)
	}
	if err := transaction.checkRetainedBytes(bytes - transaction.aliasBytes); err != nil {
		return plannedOutput{}, err
	}
	if aliases.count != 0 && transaction.aliasUpdates == nil {
		transaction.aliasUpdates = make(map[string]string, aliases.count)
	}
	for _, alias := range aliases.values[:aliases.count] {
		transaction.aliasUpdates[alias] = key
	}
	transaction.aliasBytes = bytes
	fields := map[string]JSONOutput{"key": JSONLeaf(StringValue(key))}
	if !parentID.IsZero() {
		parent, err := readString(parentID)
		resolved := readItemAlias(base.identities.aliases, transaction.aliasUpdates, "item:"+parent)
		if err != nil || parent == "" || resolved == "" {
			return plannedOutput{}, streamIssue(InvalidAssociation, "/parentId", "parent must reference an already started item")
		}
		fields["parent"] = JSONLeaf(StringValue(resolved))
	}
	output := JSONObject(fields)
	return plannedOutput{output: output, bytes: normalizedOutputBytes(output)}, nil
}

func (transaction *packageStreamTransaction) commitPrimitives() *packageStreamPrimitives {
	base := transaction.primitiveBase
	if base == nil {
		if transaction.previous != nil {
			return transaction.previous.primitives
		}
		return nil
	}
	for alias, key := range transaction.aliasUpdates {
		base.identities.aliases[alias] = key
	}
	base.items += transaction.primitiveItems
	base.aliasBytes += transaction.aliasBytes
	base.trackedBytes += transaction.trackedBytes
	base.toolCallBytes += transaction.toolCallBytes
	if len(transaction.trackChannels) != 0 && base.trackedItems == nil {
		base.trackedItems = make(map[string]streamTrackedItem)
	}
	for item, count := range transaction.trackChannels {
		if count == 0 {
			continue
		}
		owned, exists := base.trackedItems[item]
		if !exists {
			owned.key = strings.Clone(item)
		}
		owned.channels += count
		if owned.channels != 0 {
			base.trackedItems[owned.key] = owned
		} else {
			delete(base.trackedItems, item)
		}
	}

	transaction.commitBuffers(base)
	transaction.commitTools(base)
	transaction.commitArrays(base)
	transaction.commitPositions(base)
	if len(transaction.textUpdates) != 0 && base.texts == nil {
		base.texts = make(map[streamTrackKey]*TextTracker)
	}
	for key, pending := range transaction.textUpdates {
		key.item = base.trackedItems[key.item].key
		for _, delta := range pending.deltas {
			pending.tracker.Append(delta)
		}
		base.texts[key] = pending.tracker
	}
	return base
}

// --- package_stream_source.go ---

type sourceLayout struct {
	isSource bool
	fields   map[int]*sourceLayout
	items    map[int]*sourceLayout
}

func indexSourceLayout(output JSONOutput) (*sourceLayout, error) {
	if output.node == nil {
		return nil, nil
	}
	if output.node.origin == capturedProvenanceOrigin {
		return &sourceLayout{isSource: true}, nil
	}
	var layout *sourceLayout
	fields := output.node.directFields()
	for index, field := range fields {
		child, err := indexSourceLayout(field.value)
		if err != nil {
			return nil, err
		}
		if child != nil {
			if layout == nil {
				layout = &sourceLayout{fields: make(map[int]*sourceLayout)}
			}
			layout.fields[index] = child
		}
	}
	for index := range output.node.itemCount() {
		child, err := indexSourceLayout(output.node.itemAt(index))
		if err != nil {
			return nil, err
		}
		if child != nil {
			if layout == nil {
				layout = &sourceLayout{items: make(map[int]*sourceLayout)}
			}
			layout.items[index] = child
		}
	}
	return layout, nil
}

func retainIndexSources(ctx context.Context, output JSONOutput, owned Value) (JSONOutput, error) {
	layout, err := indexSourceLayout(output)
	if err != nil || layout == nil {
		return JSONOutput{}, err
	}
	return layout.restore(ctx, JSONLeaf(owned))
}

// Rebuild only containers that lead to captured sources. Their leaves borrow
// the already-owned index JSON, never the original frame or a temporary plan.
func (layout *sourceLayout) restore(ctx context.Context, output JSONOutput) (JSONOutput, error) {
	if err := ctx.Err(); err != nil {
		return JSONOutput{}, err
	}
	if layout.isSource || layout.fields != nil {
		fields, err := coreObjectFields(output)
		if err != nil {
			return JSONOutput{}, err
		}
		restored := 0
		for index := range fields {
			child := layout.fields[index]
			if child == nil {
				continue
			}
			fields[index].value, err = child.restore(ctx, fields[index].value)
			if err != nil {
				return JSONOutput{}, err
			}
			restored++
		}
		if restored != len(layout.fields) {
			return JSONOutput{}, fmt.Errorf("retained provenance field is outside its captured object")
		}
		node := &jsonOutputNode{object: true, fields: fields}
		if layout.isSource {
			node.origin = capturedProvenanceOrigin
		}
		return JSONOutput{node: node}, nil
	}
	items, err := plannedArrayItems(output)
	if err != nil {
		return JSONOutput{}, err
	}
	for index, child := range layout.items {
		if index >= len(items) {
			return JSONOutput{}, fmt.Errorf("retained provenance item is outside its captured array")
		}
		items[index], err = child.restore(ctx, items[index])
		if err != nil {
			return JSONOutput{}, err
		}
	}
	return JSONOutput{node: &jsonOutputNode{items: items}}, nil
}

func (transaction *packageStreamTransaction) indexOutput(slot int, key string, value Value) JSONOutput {
	if transaction.indexSourceUpdates != nil {
		if source, exists := transaction.indexSourceUpdates[slot][key]; exists {
			if !source.IsZero() {
				return source
			}
			return JSONLeaf(value)
		}
	}
	if transaction.previous != nil && transaction.previous.indexSources != nil {
		if source, exists := transaction.previous.indexSources[slot][key]; exists {
			return source
		}
	}
	return JSONLeaf(value)
}

func (transaction *packageStreamTransaction) commitIndexSources() []map[string]JSONOutput {
	var sources []map[string]JSONOutput
	if transaction.previous != nil {
		sources = transaction.previous.indexSources
	}
	for slot, updates := range transaction.indexSourceUpdates {
		if len(updates) == 0 {
			continue
		}
		if sources == nil {
			sources = make([]map[string]JSONOutput, len(transaction.plan.indexes))
		}
		for key, source := range updates {
			if source.IsZero() {
				delete(sources[slot], key)
				continue
			}
			if sources[slot] == nil {
				sources[slot] = make(map[string]JSONOutput)
			}
			sources[slot][key] = source
		}
	}
	return sources
}

// --- package_stream_state.go ---

type compiledPackageState struct {
	slots        []compiledPackageStateSlot
	initial      []Value
	indexes      []compiledPackageIndex
	initialBytes int
	hasCapture   bool
}

type compiledPackageStateSlot struct {
	path       string
	schema     *wireSchemaPlan
	update     *compiledOutputPlan
	updateCode runtimeExpression
	guard      stateSlotGuard
}

type stateSlotGuardKind uint8

const (
	stateGuardNone stateSlotGuardKind = iota
	stateGuardEventTypeIn
	stateGuardExistsResponseModel
	stateGuardExistsResponseID
	stateGuardExistsResponseAttrs
	stateGuardHasUsage
	stateGuardHasMetadata
	stateGuardStickyTrue
	stateGuardConstTrue
	stateGuardWireTypeIn
)

type stateSlotGuard struct {
	kind       stateSlotGuardKind
	stickyTrue bool
	eventTypes []EventType
	rawTypes   []string
}

func eventHasAnyMetadata(event *Event) bool {
	if len(event.Metadata) != 0 {
		return true
	}
	if event.Response != nil {
		if len(event.Response.Metadata) != 0 || len(event.Response.Content) != 0 {
			return true
		}
	}
	if event.Item != nil {
		if len(event.Item.Metadata) != 0 || len(event.Item.Children) != 0 || len(event.Item.ReasoningContent) != 0 {
			return true
		}
	}
	return false
}

func (guard *stateSlotGuard) isNoop(event *Event, previous Value) bool {
	if guard.stickyTrue && previous.raw == "true" {
		return true
	}
	switch guard.kind {
	case stateGuardEventTypeIn:
		for _, allowed := range guard.eventTypes {
			if event.Type == allowed {
				return false
			}
		}
		return true
	case stateGuardExistsResponseModel:
		return event.Response == nil || event.Response.Model.IsZero()
	case stateGuardExistsResponseID:
		return event.ResponseID.IsZero()
	case stateGuardExistsResponseAttrs:
		return event.Response == nil || len(event.Response.Attributes) == 0
	case stateGuardHasUsage:
		return event.Usage == nil && (event.Response == nil || event.Response.Usage == nil)
	case stateGuardHasMetadata:
		return !eventHasAnyMetadata(event)
	case stateGuardConstTrue:
		return previous.raw == "true"
	default:
		return false
	}
}

func (guard *stateSlotGuard) isNoopOnWire(fields *objectFieldView, previous Value) bool {
	if guard.stickyTrue && previous.raw == "true" {
		return true
	}
	switch guard.kind {
	case stateGuardConstTrue:
		return previous.raw == "true"
	case stateGuardWireTypeIn:
		if fields == nil {
			return false
		}
		val, exists := fields.readMember("type")
		if !exists {
			return true
		}
		raw := val.raw
		if !vmPlainQuotedString(raw) {
			return false
		}
		for _, allowed := range guard.rawTypes {
			if raw == allowed {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isSelfStateSlotRead(plan *compiledOutputPlan, slotIndex int) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	return expr.op == "read" && expr.from == "state" && expr.storageSlot == slotIndex && len(expr.pointer) == 0
}

func isRootOrInputReadPath(plan *compiledOutputPlan, path ...string) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	if expr.op != "read" || (expr.from != "root" && expr.from != "input") || expr.isRequired || len(expr.pointer) != len(path) {
		return false
	}
	for i := range path {
		if expr.pointer[i] != path[i] {
			return false
		}
	}
	return true
}

func isPureEventPredicatePlan(plan *compiledOutputPlan) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	switch expr.op {
	case "literal", "omit":
		return true
	case "read":
		return (expr.from == "root" || expr.from == "input" || expr.from == "state") && !expr.isRequired
	case "exists", "present", "not":
		return isPureEventPredicatePlan(plan.source)
	case "equal", "all", "any":
		for _, item := range plan.items {
			if !isPureEventPredicatePlan(item) {
				return false
			}
		}
		return len(plan.items) != 0
	default:
		return false
	}
}

func extractEventTypeConstraint(plan *compiledOutputPlan) ([]EventType, bool) {
	if plan == nil || plan.expression == nil {
		return nil, false
	}
	expr := plan.expression
	switch expr.op {
	case "equal":
		if len(plan.items) != 2 {
			return nil, false
		}
		left, right := plan.items[0], plan.items[1]
		if isRootOrInputReadPath(right, "type") {
			left, right = right, left
		}
		if isRootOrInputReadPath(left, "type") && right.expression != nil && right.expression.op == "literal" {
			text, err := readString(right.expression.value)
			if err == nil {
				return []EventType{EventType(text)}, true
			}
		}
		return nil, false
	case "any":
		if len(plan.items) == 0 {
			return nil, false
		}
		var out []EventType
		for _, item := range plan.items {
			types, ok := extractEventTypeConstraint(item)
			if !ok {
				return nil, false
			}
			out = append(out, types...)
		}
		return out, true
	case "all":
		for _, item := range plan.items {
			if types, ok := extractEventTypeConstraint(item); ok {
				return types, true
			}
		}
		return nil, false
	default:
		return nil, false
	}
}

func isMetadataFilterFalseWhenEmpty(plan *compiledOutputPlan) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	switch expr.op {
	case "not":
		// not(equal(filter(metadata), []))
		if src := plan.source; src != nil && src.expression != nil && src.expression.op == "equal" && len(src.items) == 2 {
			left, right := src.items[0], src.items[1]
			if right.expression != nil && right.expression.op == "literal" && right.expression.value.raw == "[]" {
				return isEmptyWhenNoMetadataArray(left)
			}
			if left.expression != nil && left.expression.op == "literal" && left.expression.value.raw == "[]" {
				return isEmptyWhenNoMetadataArray(right)
			}
		}
	case "all":
		for _, item := range plan.items {
			if isMetadataFilterFalseWhenEmpty(item) {
				return true
			}
		}
	case "if":
		if plan.otherwise == nil || (plan.otherwise.expression != nil && plan.otherwise.expression.op == "literal" && plan.otherwise.expression.value.raw == "false") {
			return isMetadataAnyExistsPlan(plan.when)
		}
	}
	return false
}

func isMetadataAnyExistsPlan(plan *compiledOutputPlan) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	switch expr.op {
	case "exists", "present":
		return isMetadataFieldOrIndexRead(plan.source)
	case "any":
		if len(plan.items) == 0 {
			return false
		}
		for _, item := range plan.items {
			if !isMetadataAnyExistsPlan(item) {
				return false
			}
		}
		return true
	}
	return false
}

func isMetadataFieldOrIndexRead(plan *compiledOutputPlan) bool {
	return isMetadataFieldRead(plan) ||
		isRootOrInputReadPath(plan, "metadata", "0") ||
		isRootOrInputReadPath(plan, "response", "metadata", "0") ||
		isRootOrInputReadPath(plan, "item", "metadata", "0")
}

func isEmptyWhenNoMetadataArray(plan *compiledOutputPlan) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	switch expr.op {
	case "filter", "map":
		return isEmptyWhenNoMetadataArray(plan.source)
	case "concat":
		if len(plan.items) == 0 {
			return false
		}
		for _, item := range plan.items {
			if !isEmptyWhenNoMetadataArray(item) {
				return false
			}
		}
		return true
	case "if":
		// if(exists(/metadata), /metadata, []) or if(present(...), ..., [])
		if plan.otherwise != nil && plan.otherwise.expression != nil &&
			((plan.otherwise.expression.op == "literal" && plan.otherwise.expression.value.raw == "[]") ||
				(plan.otherwise.expression.op == "array" && len(plan.otherwise.items) == 0)) {
			if plan.when != nil && plan.when.expression != nil &&
				(plan.when.expression.op == "exists" || plan.when.expression.op == "present") &&
				isMetadataFieldRead(plan.when.source) {
				return true
			}
			return isEmptyWhenNoMetadataArray(plan.then)
		}
	case "read":
		return isMetadataFieldRead(plan)
	}
	return false
}

func isMetadataFieldRead(plan *compiledOutputPlan) bool {
	return isRootOrInputReadPath(plan, "metadata") ||
		isRootOrInputReadPath(plan, "response", "metadata") ||
		isRootOrInputReadPath(plan, "item", "metadata")
}

func compileStateSlotGuard(plan *compiledOutputPlan, slotIndex int, isDecode bool) stateSlotGuard {
	if plan == nil || plan.expression == nil || plan.hasCapture || plan.hasSourceCapture || plan.hasStreamWrites {
		return stateSlotGuard{}
	}
	expr := plan.expression
	if expr.op == "literal" && expr.value.raw == "true" {
		return stateSlotGuard{kind: stateGuardConstTrue, stickyTrue: true}
	}
	switch expr.op {
	case "if":
		// Support single if or nested if-else-if chain terminating at read(state, self).
		var types []EventType
		var rawTypes []string
		allTypes := true
		cur := plan
		for cur != nil && cur.expression != nil && cur.expression.op == "if" {
			if !isPureEventPredicatePlan(cur.when) {
				allTypes = false
				break
			}
			if branchTypes, ok := extractEventTypeConstraint(cur.when); ok {
				types = append(types, branchTypes...)
				for _, t := range branchTypes {
					rawTypes = append(rawTypes, `"`+string(t)+`"`)
				}
			} else {
				allTypes = false
				break
			}
			if isSelfStateSlotRead(cur.otherwise, slotIndex) {
				if allTypes && len(types) != 0 {
					if isDecode {
						return stateSlotGuard{kind: stateGuardWireTypeIn, rawTypes: rawTypes}
					}
					return stateSlotGuard{kind: stateGuardEventTypeIn, eventTypes: types}
				}
				break
			}
			cur = cur.otherwise
		}
		if !isDecode && isSelfStateSlotRead(plan.otherwise, slotIndex) && plan.when != nil && plan.when.expression != nil &&
			(plan.when.expression.op == "exists" || plan.when.expression.op == "present") {
			if isRootOrInputReadPath(plan.when.source, "response", "model") {
				return stateSlotGuard{kind: stateGuardExistsResponseModel}
			}
			if isRootOrInputReadPath(plan.when.source, "responseId") {
				return stateSlotGuard{kind: stateGuardExistsResponseID}
			}
		}
	case "let":
		// let(x = if(equal(/type, ...), ..., omit), if(present(x), ..., read(state, self)))
		if isDecode && plan.body != nil && plan.body.expression != nil && plan.body.expression.op == "if" &&
			isSelfStateSlotRead(plan.body.otherwise, slotIndex) &&
			plan.body.when != nil && plan.body.when.expression != nil &&
			(plan.body.when.expression.op == "exists" || plan.body.when.expression.op == "present") &&
			plan.body.when.source != nil && plan.body.when.source.expression != nil &&
			plan.body.when.source.expression.op == "read" && plan.body.when.source.expression.from == "binding" &&
			plan.body.when.source.expression.storageSlot == expr.storageSlot &&
			len(plan.body.when.source.expression.pointer) == 0 {
			var rawTypes []string
			cur := plan.source
			valid := false
			for cur != nil && cur.expression != nil && cur.expression.op == "if" {
				if !isPureEventPredicatePlan(cur.when) {
					valid = false
					break
				}
				branchTypes, ok := extractEventTypeConstraint(cur.when)
				if !ok {
					valid = false
					break
				}
				for _, t := range branchTypes {
					rawTypes = append(rawTypes, `"`+string(t)+`"`)
				}
				if cur.otherwise == nil || (cur.otherwise.expression != nil && cur.otherwise.expression.op == "omit") {
					valid = len(rawTypes) != 0
					break
				}
				cur = cur.otherwise
			}
			if valid {
				return stateSlotGuard{kind: stateGuardWireTypeIn, rawTypes: rawTypes}
			}
		}
	case "merge":
		if len(plan.items) == 2 && isSelfStateSlotRead(plan.items[0], slotIndex) {
			second := plan.items[1]
			if second != nil && second.expression != nil && second.expression.op == "if" &&
				second.when != nil && second.when.expression != nil &&
				(second.when.expression.op == "exists" || second.when.expression.op == "present") &&
				isRootOrInputReadPath(second.when.source, "response", "attributes") &&
				second.otherwise != nil && second.otherwise.expression != nil &&
				second.otherwise.expression.op == "object" {
				fields, _ := second.otherwise.readCollections()
				if len(fields) == 0 {
					return stateSlotGuard{kind: stateGuardExistsResponseAttrs}
				}
			}
		}
	case "merge_usage":
		hasSelf := false
		allKnown := len(plan.items) >= 2
		for _, item := range plan.items {
			if isSelfStateSlotRead(item, slotIndex) {
				hasSelf = true
			} else if !isRootOrInputReadPath(item, "usage") && !isRootOrInputReadPath(item, "response", "usage") {
				allKnown = false
				break
			}
		}
		if hasSelf && allKnown {
			return stateSlotGuard{kind: stateGuardHasUsage}
		}
	case "any":
		hasSelf := false
		var types []EventType
		allTypes := true
		allPure := len(plan.items) >= 2
		allMeta := len(plan.items) >= 2
		for _, item := range plan.items {
			if isSelfStateSlotRead(item, slotIndex) {
				hasSelf = true
				continue
			}
			if !isMetadataFilterFalseWhenEmpty(item) {
				allMeta = false
			}
			if !isPureEventPredicatePlan(item) {
				allPure = false
				allTypes = false
				continue
			}
			if branchTypes, ok := extractEventTypeConstraint(item); ok {
				types = append(types, branchTypes...)
			} else {
				allTypes = false
			}
		}
		if hasSelf && allMeta {
			return stateSlotGuard{kind: stateGuardHasMetadata, stickyTrue: true}
		}
		if hasSelf && allPure {
			if allTypes && len(types) != 0 {
				return stateSlotGuard{kind: stateGuardEventTypeIn, stickyTrue: true, eventTypes: types}
			}
			return stateSlotGuard{kind: stateGuardStickyTrue, stickyTrue: true}
		}
	}
	return stateSlotGuard{}
}

type packageStreamState struct {
	semanticRanges         *deliveryRangeStream
	primitives             *packageStreamPrimitives
	scope                  Scope
	slots                  []Value
	slotRegions            []JSONOutput
	indexes                []map[string]Value
	indexSources           []map[string]JSONOutput
	indexItems, indexBytes int
	items                  int
	bytes                  int
	slotBytes              int
	hasRendered            bool
	hasTerminal            bool
}

// Updates are staged separately from retained state. The outer event boundary
// commits only after decoding, provenance and native reconciliation succeed.
type packageStreamTransaction struct {
	semanticRanges                 *deliveryRangeStream
	conversion                     *streamConversionBinding
	dispositions                   []streamDispositionRequest
	diagnostics                    *DiagnosticSink
	pendingDiagnostics             DiagnosticSink
	trackChannels                  map[string]int
	bufferUpdates                  map[streamTrackKey]*pendingStreamBuffer
	bufferByteDelta                int
	primitiveItems                 int
	toolUpdates                    map[streamTrackKey]*pendingStreamTool
	toolCallUpdates                map[streamTrackKey]string
	toolBufferDelta                int
	textUpdates                    map[streamTrackKey]*pendingStreamText
	arrayUpdates                   map[streamTrackKey]streamArrayTracker
	positionUpdates                map[streamTrackKey]*pendingStreamPositions
	positionEnds                   map[string]int64
	positionItems                  int
	primitiveBase                  *packageStreamPrimitives
	aliasUpdates                   map[string]string
	aliasBytes                     int
	trackedBytes                   int
	toolCallBytes                  int
	owner                          *EvaluationState
	key                            executionStateKey
	plan                           *compiledPackageState
	scope                          Scope
	previous                       *packageStreamState
	next                           []Value
	nextRegions                    []JSONOutput
	indexUpdates                   []packageIndexUpdate
	indexSourceUpdates             []map[string]JSONOutput
	indexItemDelta, indexByteDelta int
	bytes                          int
	slotBytes                      int
	hasRendered                    bool
	hasTerminal                    bool
}

func compilePackageState(declarations map[string]ProtocolStateSlot, indexes []compiledPackageIndex, direction Direction, path string, compiler *expressionCompiler, scope *expressionScope) (*compiledPackageState, error) {
	slots := make(map[string]ProtocolWireStateSlot, len(declarations))
	for name, declaration := range declarations {
		slots[name] = ProtocolWireStateSlot{Schema: declaration.Schema, Initial: declaration.Initial}
	}
	plan, err := compilePackageStateSlots(slots, indexes, direction, path, compiler, scope)
	if err != nil || plan == nil {
		return plan, err
	}
	for index, name := range sortedKeys(declarations) {
		update, err := compiler.compilePlan(declarations[name].Update, plan.slots[index].path+"/update", *scope, 1)
		if err != nil {
			return nil, err
		}
		plan.slots[index].update = update
		plan.slots[index].guard = compileStateSlotGuard(update, index, isPackageDecodeDirection(direction))
		if update.hasCapture || update.hasSourceCapture {
			plan.hasCapture = true
		}
	}
	return plan, nil
}

func compilePackageStateSlots(declarations map[string]ProtocolWireStateSlot, indexes []compiledPackageIndex, direction Direction, path string, compiler *expressionCompiler, scope *expressionScope) (*compiledPackageState, error) {
	if len(declarations)+len(indexes) == 0 {
		return nil, nil
	}
	if !isEventDirection(direction) {
		return nil, fmt.Errorf("%s: state requires an event direction", path)
	}
	names := sortedKeys(declarations)
	plan := &compiledPackageState{slots: make([]compiledPackageStateSlot, len(names)), initial: make([]Value, len(names)), indexes: indexes}
	scope.stateSlots = make(map[string]expressionBinding, len(names))
	for index, name := range names {
		if !definitionIdentifier.MatchString(name) {
			return nil, fmt.Errorf("%s/%s: invalid state slot identifier", path, escapePointer(name))
		}
		declaration := declarations[name]
		schema := declaration.Schema
		scope.stateSlots[name] = expressionBinding{slot: index, result: schema.Type, schema: &schema}
		plan.slots[index].path = path + "/" + escapePointer(name)
		var err error
		plan.slots[index].schema, err = compiler.compileWireSchemaPlan(&schema)
		if err != nil {
			return nil, locateMappingError(plan.slots[index].path+"/schema", err)
		}
		if !declaration.Initial.IsZero() {
			if err := plan.slots[index].schema.validate(context.Background(), declaration.Initial, plan.slots[index].path+"/initial", compiler.limits); err != nil {
				return nil, err
			}
			plan.initial[index] = Value{raw: strings.Clone(declaration.Initial.raw)}
		}
		plan.initialBytes += len(plan.initial[index].raw)
		if plan.initialBytes > compiler.limits.BufferBytes {
			return nil, locateMappingError(path, resourceFailure("stream", "state_bytes", compiler.limits.BufferBytes, plan.initialBytes))
		}
	}
	return plan, nil
}

func (compiled *Compiled) beginPackageTransaction(direction Direction, options EvaluationContext) (EvaluationContext, *packageStreamTransaction, error) {

	plan := compiled.mappings[direction].streamState
	if plan == nil {
		options.packageTransaction = nil
		return options, nil, nil
	}
	key := executionStateKey{compiled: compiled, direction: direction}
	if active := options.packageTransaction; active != nil && active.key == key {
		if active.scope != options.Scope {
			return options, nil, streamIssue(ResourceScopeMismatch, "/state", "event state belongs to another stream scope")
		}
		return options, nil, nil
	}
	if options.State == nil {
		return options, nil, fmt.Errorf("declared event state requires one EvaluationState per stream")
	}
	if budget := options.State.retention.budget; budget != nil && !options.previewStreamState {
		budget.constrain(compiled.limits)
	}
	previous := options.State.packageStates[key]
	if previous != nil && previous.scope != options.Scope {
		return options, nil, streamIssue(ResourceScopeMismatch, "/state", "event state belongs to another stream scope")
	}
	if previous == nil && len(options.State.packageStates) >= compiled.limits.StateItems {
		return options, nil, resourceFailure("stream", "state_instances", compiled.limits.StateItems, len(options.State.packageStates)+1)
	}
	transaction := &packageStreamTransaction{owner: options.State, key: key, plan: plan, scope: options.Scope, previous: previous, conversion: options.conversion, diagnostics: options.Diagnostics}
	if previous != nil {
		transaction.hasRendered, transaction.hasTerminal = previous.hasRendered, previous.hasTerminal
	}
	options.packageTransaction = transaction
	return options, transaction, nil
}

func (transaction *packageStreamTransaction) values() []Value {
	if transaction == nil {
		return nil
	}
	if transaction.next != nil {
		return transaction.next
	}
	if transaction.previous != nil {
		return transaction.previous.slots
	}
	return transaction.plan.initial
}

func (transaction *packageStreamTransaction) slotRegions() []JSONOutput {
	if transaction == nil {
		return nil
	}
	if transaction.next != nil {
		return transaction.nextRegions
	}
	if transaction.previous != nil {
		return transaction.previous.slotRegions
	}
	return nil
}

func (transaction *packageStreamTransaction) keepSlots() {
	transaction.nextRegions, transaction.slotBytes = transaction.slotRegions(), transaction.currentSlotBytes()
	transaction.next = transaction.values()
}

func (transaction *packageStreamTransaction) stage(state evaluation, isRendered bool) error {
	if transaction == nil {
		return nil
	}
	previous := transaction.values()
	hasRegions := len(transaction.slotRegions()) != 0
	next, regions, bytes, err := evaluatePackageStateRegions(transaction.plan, previous, transaction.currentSlotBytes(), hasRegions, state, transaction.owner)
	if err != nil {
		return err
	}
	if err := transaction.checkRetainedBytes(bytes - transaction.currentSlotBytes()); err != nil {
		return err
	}
	if err := state.ctx.Err(); err != nil {
		return err
	}
	if !isPackageDecodeDirection(transaction.key.direction) {
		transaction.hasRendered = transaction.hasRendered || isRendered
		if event, ok := state.coreDocument.(*Event); ok {
			transaction.hasTerminal = transaction.hasTerminal || event.Type == ResponseFinished || event.Type == OperationFailed || event.Type == OperationCancelled
		} else {
			kind, err := state.readPackageInput([]string{"type"})
			if err != nil {
				return err
			}
			transaction.hasTerminal = transaction.hasTerminal || kind.value.IsString(string(ResponseFinished)) || kind.value.IsString(string(OperationFailed)) || kind.value.IsString(string(OperationCancelled))
		}
	}
	transaction.next, transaction.nextRegions, transaction.slotBytes = next, regions, bytes
	transaction.bytes = transaction.retainedBytes()
	return transaction.checkSharedRetention()
}

func vmValMatchesSlot(tape *vmTape, val vmVal, previous Value) bool {
	switch val.tag() {
	case vmOmit:
		return previous.IsZero()
	case vmSpan:
		return val.raw == previous.raw
	case vmTrue:
		return previous.raw == "true"
	case vmFalse:
		return previous.raw == "false"
	case vmNull:
		return previous.raw == "null"
	case vmInteger:
		var digits [20]byte
		return string(strconv.AppendInt(digits[:0], int64(val.word)>>9, 10)) == previous.raw
	case vmText:
		return len(previous.raw) == len(val.raw)+2 && previous.raw[0] == '"' && previous.raw[len(previous.raw)-1] == '"' && previous.raw[1:len(previous.raw)-1] == val.raw
	case vmObject:
		return tape.container(val).count == 0 && previous.raw == "{}"
	case vmArray:
		return tape.container(val).count == 0 && previous.raw == "[]"
	default:
		return false
	}
}

func evaluatePackageStateRegions(plan *compiledPackageState, previous []Value, previousBytes int, hasRegions bool, state evaluation, owner *EvaluationState) ([]Value, []JSONOutput, int, error) {
	if len(plan.slots) == 0 {
		return previous, nil, previousBytes, nil
	}
	state.streamSlots = previous
	if !hasRegions && state.acceptsVMTape() && (state.capture == nil || !plan.hasCapture) {
		coreEvent, _ := state.coreDocument.(*Event)
		canBudgetGuard := state.documentTrace == nil && state.capture == nil &&
			state.budget != nil && state.budget.stepLimit-state.budget.steps >= 64
		canGuard := coreEvent != nil && canBudgetGuard
		var wireFields *objectFieldView
		canWireGuard := false
		if !canGuard && coreEvent == nil && canBudgetGuard && state.objectReader != nil && !state.input.IsZero() {
			wireFields = state.objectReader.fieldsFor(state.input)
			if wireFields == nil && state.input.IsObject() {
				wireFields, _ = state.objectReader.readFields(state.input, state.valueReader)
			}
			canWireGuard = wireFields != nil
		}
		if canGuard {
			allNoop := true
			for index := range plan.slots {
				if !plan.slots[index].guard.isNoop(coreEvent, previous[index]) {
					allNoop = false
					break
				}
			}
			if allNoop {
				return previous, nil, previousBytes, nil
			}
		} else if canWireGuard {
			allNoop := true
			for index := range plan.slots {
				if !plan.slots[index].guard.isNoopOnWire(wireFields, previous[index]) {
					allNoop = false
					break
				}
			}
			if allNoop {
				return previous, nil, previousBytes, nil
			}
		}
		tape, arena := borrowVMTape(owner)
		defer releaseVMTape(tape, arena)
		rt := tape.runtime
		pooledRT := rt == nil
		if pooledRT {
			rt = vmRuntimePool.Get().(*vmRuntime)
			tape.runtime = rt
			defer func() {
				tape.runtime = nil
				rt.evalStorage = evaluation{}
				clear(rt.bindingsStorage[:])
				vmRuntimePool.Put(rt)
			}()
		} else {
			defer func() {
				rt.evalStorage = evaluation{}
				clear(rt.bindingsStorage[:])
			}()
		}
		var next []Value
		var regions []JSONOutput
		bytes := previousBytes
		for index, slot := range plan.slots {
			if canGuard && slot.guard.isNoop(coreEvent, previous[index]) {
				continue
			}
			if canWireGuard && slot.guard.isNoopOnWire(wireFields, previous[index]) {
				continue
			}
			tape.items = tape.items[:0]
			tape.groups = tape.groups[:0]
			prog := slot.updateCode.executable
			root := slot.updateCode.root
			if !prog.hasRootAddress(root) {
				return nil, nil, 0, fmt.Errorf("mapping has no admitted instruction root")
			}
			rt.evalStorage = state
			slotState := &rt.evalStorage
			if !plan.hasCapture {
				slotState.capture = nil
			}
			if count := int(prog.bindingCount(root)); count != 0 {
				if count <= len(rt.bindingsStorage) {
					clear(rt.bindingsStorage[:count])
					slotState.bindings = rt.bindingsStorage[:count]
				} else {
					slotState.bindings = make([]JSONOutput, count)
				}
			}
			slotState.checkCancellationOnNextStep()
			val, err := prog.execRegisters(root, slotState, false, nil, tape)
			if err != nil {
				return nil, nil, 0, err
			}
			if vmValMatchesSlot(tape, val, previous[index]) {
				continue
			}
			out := tape.output(val)
			if hasRetainedStreamValue(out) {
				region, err := ownStreamValue(slotState, out, false)
				if err != nil {
					return nil, nil, 0, err
				}
				size := normalizedOutputBytes(region)
				if err := validateRetainedStreamValue(slotState.ctx, region, size, slot.schema, slot.path, slotState.budget.limits); err != nil {
					return nil, nil, 0, err
				}
				if next == nil {
					next = make([]Value, len(plan.slots))
					copy(next, previous)
				}
				if regions == nil {
					regions = make([]JSONOutput, len(plan.slots))
				}
				bytes += size - next[index].Len()
				next[index] = Value{}
				regions[index] = region
				continue
			}
			value, err := retainPackageStateSlot(slot, out, previous[index], *slotState)
			if err != nil {
				return nil, nil, 0, err
			}
			if spanIdentity(value.raw) == spanIdentity(previous[index].raw) {
				continue
			}
			if next == nil {
				next = make([]Value, len(plan.slots))
				copy(next, previous)
			}
			bytes += value.Len() - next[index].Len()
			next[index] = value
		}
		if next == nil {
			return previous, nil, previousBytes, nil
		}
		return next, regions, bytes, nil
	}
	next := make([]Value, len(plan.slots))
	var regions []JSONOutput
	bytes := 0
	for index, slot := range plan.slots {
		output, err := slot.updateCode.build(state)
		if err != nil {
			return nil, nil, 0, err
		}
		if hasRetainedStreamValue(output.output) {
			region, err := ownStreamValue(&state, output.output, false)
			if err != nil {
				return nil, nil, 0, err
			}
			size := normalizedOutputBytes(region)
			if err := validateRetainedStreamValue(state.ctx, region, size, slot.schema, slot.path, state.budget.limits); err != nil {
				return nil, nil, 0, err
			}
			if regions == nil {
				regions = make([]JSONOutput, len(plan.slots))
			}
			regions[index], bytes = region, bytes+size
			continue
		}
		value, err := retainPackageStateSlot(slot, output.output, previous[index], state)
		if err != nil {
			return nil, nil, 0, err
		}
		next[index], bytes = value, bytes+value.Len()
	}
	return next, regions, bytes, nil
}

func retainPackageStateSlot(slot compiledPackageStateSlot, output JSONOutput, previous Value, state evaluation) (Value, error) {
	if output.IsZero() {
		return Value{}, nil
	}
	value, err := output.Encode(state.ctx)
	if err != nil {
		return Value{}, err
	}
	if value.raw == previous.raw {
		return previous, nil
	}
	if err := slot.schema.validate(state.ctx, value, slot.path, state.budget.limits); err != nil {
		return Value{}, err
	}
	// Selected fragments must not retain an entire frame.
	value.raw = state.cloneOwnedSpan(value.raw)
	return value, nil
}

func (transaction *packageStreamTransaction) currentSlotBytes() int {
	if transaction.next != nil {
		return transaction.slotBytes
	}
	if transaction.previous != nil {
		return transaction.previous.slotBytes
	}
	return transaction.plan.initialBytes
}

// Index records, dynamic identities, trackers and interval spans share the
// owner's budget. Fixed slots and aliases of an existing identity add no item.
func (transaction *packageStreamTransaction) retainedItems() int {
	items := transaction.indexItemDelta + transaction.primitiveItems + transaction.positionItems
	primitives, ranges := transaction.primitiveBase, transaction.semanticRanges
	if transaction.previous != nil {
		items += transaction.previous.indexItems
		if primitives == nil {
			primitives = transaction.previous.primitives
		}
		if ranges == nil {
			ranges = transaction.previous.semanticRanges
		}
	}
	if primitives != nil {
		items += primitives.items + primitives.positionItems
	}
	if ranges != nil {
		items += ranges.items
	}
	return items
}

func (transaction *packageStreamTransaction) checkRetainedItems(additional int) error {
	items := transaction.owner.packageStateItems + transaction.retainedItems() + additional
	if transaction.previous != nil {
		items -= transaction.previous.items
	}
	limit := transaction.key.compiled.limits.StateItems
	if items > limit {
		return resourceFailure("stream", "state_items", limit, items)
	}
	return nil
}

// All retained payloads share one budget. Category deltas keep appending a
// frame constant-time without granting each table a separate buffer allowance.
func (transaction *packageStreamTransaction) retainedBytes() int {
	bytes := transaction.currentSlotBytes() + transaction.indexByteDelta + transaction.aliasBytes + transaction.trackedBytes + transaction.toolCallBytes + transaction.toolBufferDelta + transaction.bufferByteDelta
	ranges := transaction.semanticRanges
	if ranges == nil && transaction.previous != nil {
		ranges = transaction.previous.semanticRanges
	}
	if ranges != nil {
		bytes += ranges.bytes + ranges.stagedBytes
	}
	if transaction.previous != nil {
		bytes += transaction.previous.indexBytes
		if primitives := transaction.previous.primitives; primitives != nil {
			bytes += primitives.aliasBytes + primitives.trackedBytes + primitives.toolCallBytes + primitives.toolBuffered + primitives.buffered
		}
	}
	return bytes
}

func (transaction *packageStreamTransaction) checkRetainedBytes(additional int) error {
	bytes := transaction.owner.packageStateBytes + transaction.retainedBytes() + additional
	if transaction.previous != nil {
		bytes -= transaction.previous.bytes
	}
	limit := transaction.key.compiled.limits.BufferBytes
	if bytes > limit {
		return resourceFailure("stream", "state_bytes", limit, bytes)
	}
	return nil
}

func (transaction *packageStreamTransaction) finish(err error) {
	if transaction == nil {
		return
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			transaction.owner.releasePackageState(transaction.key)
		}
		transaction.next, transaction.nextRegions = nil, nil
		return
	}
	if transaction.next == nil {
		return
	}
	if transaction.owner.packageStates == nil {
		transaction.owner.packageStates = make(map[executionStateKey]*packageStreamState)
	}
	if transaction.previous != nil {
		transaction.owner.packageStateBytes -= transaction.previous.bytes
		transaction.owner.packageStateItems -= transaction.previous.items
	}
	items := transaction.retainedItems()
	indexes, indexItems, indexBytes := transaction.commitIndexes()
	indexSources := transaction.commitIndexSources()
	transaction.owner.packageStateItems += items
	primitives := transaction.commitPrimitives()
	ranges := transaction.semanticRanges
	if ranges != nil {
		transaction.bytes -= ranges.stagedBytes
		if err := ranges.commit(); err != nil {
			panic(err) // Only a compiled SHA-256 tracker is cloned at commit.
		}
	} else if transaction.previous != nil {
		ranges = transaction.previous.semanticRanges
	}
	transaction.owner.packageStates[transaction.key] = &packageStreamState{
		semanticRanges: ranges,
		primitives:     primitives, scope: transaction.scope,
		slots: transaction.next, slotRegions: transaction.nextRegions, slotBytes: transaction.slotBytes,
		indexes: indexes, indexSources: indexSources, indexItems: indexItems, indexBytes: indexBytes, items: items,
		bytes: transaction.bytes, hasRendered: transaction.hasRendered, hasTerminal: transaction.hasTerminal,
	}
	transaction.owner.packageStateBytes += transaction.bytes
	transaction.owner.retention.commit(transaction.owner.packageStateItems, transaction.owner.packageStateBytes)
	transaction.commitDiagnostics()
	transaction.next, transaction.nextRegions = nil, nil
}

func (state *EvaluationState) releasePackageState(key executionStateKey) {
	if previous := state.packageStates[key]; previous != nil {
		state.packageStateItems -= previous.items
		state.packageStateBytes -= previous.bytes
		delete(state.packageStates, key)
		state.retention.commit(state.packageStateItems, state.packageStateBytes)
	}
}

// --- package_stream_text.go ---

type streamTrackKey struct{ channel, item string }

type pendingStreamText struct {
	tracker *TextTracker
	deltas  []string
}

func (pending *pendingStreamText) snapshotSuffix(snapshot string) (string, error) {
	suffix, err := pending.tracker.SnapshotSuffix(snapshot)
	if err != nil {
		return "", err
	}
	for _, delta := range pending.deltas {
		if !strings.HasPrefix(suffix, delta) {
			return "", streamIssue(UpstreamContractViolation, "snapshot", "cumulative content rewrote a staged prefix")
		}
		suffix = suffix[len(delta):]
	}
	return suffix, nil
}

func (expression *expressionOperands) trackStreamText(state evaluation, keyOutput, textOutput plannedOutput) (plannedOutput, error) {
	key, err := readPlannedString(keyOutput.output)
	if err != nil {
		return plannedOutput{}, err
	}
	text, err := readPlannedString(textOutput.output)
	if err != nil {
		return plannedOutput{}, err
	}
	transaction := state.streamTransaction
	base := transaction.primitives()
	channel := streamTrackKey{channel: expression.trackerName, item: key}
	pending := transaction.textUpdates[channel]
	isNew := pending == nil && base.texts[channel] == nil
	if pending == nil {
		tracker := base.texts[channel]
		if tracker == nil {
			tracker = &TextTracker{}
		}
		pending = &pendingStreamText{tracker: tracker}
	}
	delta := text
	if expression.policy == "snapshot" {
		delta, err = pending.snapshotSuffix(text)
		if err != nil {
			return plannedOutput{}, err
		}
	}
	if delta != "" {
		pending.deltas = append(pending.deltas, delta)
	}
	if isNew {
		if err := transaction.reserveTrackChannel(key); err != nil {
			return plannedOutput{}, err
		}
	}
	if transaction.textUpdates == nil {
		transaction.textUpdates = make(map[streamTrackKey]*pendingStreamText)
	}
	transaction.textUpdates[channel] = pending
	return plannedLeaf(StringValue(delta)), nil
}

// --- package_stream_tool.go ---

type streamTrackedTool struct {
	kind                 InputKind
	callID               string
	text                 TextTracker
	input                strings.Builder
	bufferStart, emitted int
	isDone               bool
	isPlaceholder        bool
}

type pendingStreamTool struct {
	tool                               *streamTrackedTool
	kind                               InputKind
	callID                             string
	deltas                             []string
	deltaBytes, emitted, retainedBytes int
	isDone                             bool
}

type streamToolObservation struct {
	kind                                    InputKind
	callID                                  string
	text                                    string
	hasText, isSnapshot, isDone, shouldEmit bool
}

func readStreamToolObservation(output JSONOutput, reader *valueReader) (streamToolObservation, error) {
	var result streamToolObservation
	if plannedJSONType(output) != "object" {
		return result, fmt.Errorf("tool observation requires an object")
	}
	for _, field := range []struct {
		name   string
		target *bool
	}{{"snapshot", &result.isSnapshot}, {"done", &result.isDone}, {"emit", &result.shouldEmit}} {
		value, err := readOutputPointer(output, []string{field.name}, reader)
		if err != nil {
			return result, err
		}
		*field.target, err = readPlannedBoolean(value)
		if err != nil {
			return result, fmt.Errorf("tool %s: %w", field.name, err)
		}
	}
	for _, name := range []string{"kind", "callId", "text"} {
		value, err := readOutputPointer(output, []string{name}, reader)
		if err != nil {
			return result, err
		}
		if value.IsZero() {
			continue
		}
		text, err := readPlannedString(value)
		if err != nil {
			return result, err
		}
		switch name {
		case "kind":
			result.kind = InputKind(text)
		case "callId":
			result.callID = text
		case "text":
			result.text, result.hasText = text, true
		}
	}
	return result, nil
}

// contents is needed only for JSON snapshots/completion or withheld output.
// Ordinary argument deltas never rebuild their previously received prefix.
func (pending *pendingStreamTool) contents(extra string) string {
	if pending.tool.input.Len() == 0 && len(pending.deltas) == 0 {
		return extra
	}
	if extra == "" && len(pending.deltas) == 0 {
		return pending.tool.input.String()
	}
	var joined strings.Builder
	joined.Grow(pending.tool.input.Len() + pending.deltaBytes + len(extra))
	joined.WriteString(pending.tool.input.String())
	for _, delta := range pending.deltas {
		joined.WriteString(delta)
	}
	joined.WriteString(extra)
	return joined.String()
}

func (expression *expressionOperands) trackStreamTool(state evaluation, keyOutput, observationOutput plannedOutput) (plannedOutput, error) {
	key, err := readPlannedString(keyOutput.output)
	if err != nil {
		return plannedOutput{}, err
	}
	observation, err := readStreamToolObservation(observationOutput.output, state.valueReader)
	if err != nil {
		return plannedOutput{}, err
	}
	transaction, channel := state.streamTransaction, streamTrackKey{channel: expression.trackerName, item: key}
	base := transaction.primitives()
	pending := transaction.toolUpdates[channel]
	isNew := pending == nil && base.tools[channel] == nil
	if pending == nil {
		tool := base.tools[channel]
		if tool == nil {
			tool = &streamTrackedTool{kind: observation.kind}
		}
		pending = &pendingStreamTool{tool: tool, kind: tool.kind, callID: tool.callID, emitted: tool.emitted, retainedBytes: tool.input.Len(), isDone: tool.isDone}
	}
	if pending.kind != JSONInput && pending.kind != TextInput || observation.kind != "" && observation.kind != pending.kind {
		return plannedOutput{}, streamIssue(InvalidAssociation, key, "tool identity or input type changed during a call")
	}
	if pending.callID != "" && observation.callID != "" && pending.callID != observation.callID {
		return plannedOutput{}, streamIssue(InvalidAssociation, key, "tool identity or input type changed during a call")
	}
	if !pending.isDone && pending.tool.isPlaceholder && observation.hasText && (observation.text != "" || observation.isSnapshot) {
		// A declared initial placeholder owns no argument prefix once real input
		// arrives. Stage a fresh tracker so a rejected frame preserves the old one.
		transaction.toolBufferDelta -= pending.retainedBytes
		pending.tool = &streamTrackedTool{kind: pending.kind, callID: pending.callID}
		pending.retainedBytes, pending.emitted = 0, 0
	}
	callID := pending.callID
	if observation.callID != "" {
		callID = observation.callID
	}
	callKey := streamTrackKey{channel: channel.channel, item: callID}
	hasNewCall := false
	if callID != "" {
		previous := transaction.toolCallUpdates[callKey]
		if previous == "" {
			previous = base.toolCalls[callKey]
		}
		if previous != "" && previous != key {
			return plannedOutput{}, streamIssue(InvalidAssociation, key, "call ID is associated with multiple tool items")
		}
		hasNewCall = previous == ""
	}
	delta := observation.text
	if !observation.hasText {
		delta = ""
	}
	if pending.isDone {
		if !observation.isDone || observation.hasText && !observation.isSnapshot {
			return plannedOutput{}, streamIssue(UpstreamContractViolation, key, "tool input arrived after completion")
		}
		if observation.hasText {
			tracker := pendingStreamText{tracker: &pending.tool.text, deltas: pending.deltas}
			delta, err = tracker.snapshotSuffix(observation.text)
			if err != nil || delta != "" {
				if err == nil {
					err = streamIssue(UpstreamContractViolation, key, "tool input arrived after completion")
				}
				return plannedOutput{}, err
			}
		}
	} else if observation.hasText && observation.isSnapshot {
		if pending.kind == JSONInput {
			delta, err = JSONToolSnapshotSuffix(pending.contents(""), observation.text)
		} else {
			tracker := pendingStreamText{tracker: &pending.tool.text, deltas: pending.deltas}
			delta, err = tracker.snapshotSuffix(observation.text)
		}
		if err != nil {
			return plannedOutput{}, err
		}
	}
	received := pending.tool.text.Length() + pending.deltaBytes + len(delta)
	retained := received - pending.emitted
	if pending.kind == JSONInput {
		retained = pending.tool.input.Len() + pending.deltaBytes + len(delta)
	}
	callBytes := 0
	if hasNewCall {
		callBytes = len(callID)
	}
	if err := transaction.checkRetainedBytes(retained - pending.retainedBytes + callBytes); err != nil {
		return plannedOutput{}, err
	}
	var complete string
	hasComplete := false
	contents := func() string {
		if !hasComplete {
			complete, hasComplete = pending.contents(delta), true
		}
		return complete
	}
	if observation.isDone && !pending.isDone && pending.kind == JSONInput {
		if err := validateCompletedToolInput(key, pending.kind, contents()); err != nil {
			return plannedOutput{}, err
		}
	}
	suffix := ""
	if observation.shouldEmit {
		if pending.emitted == pending.tool.text.Length()+pending.deltaBytes {
			suffix = delta
		} else {
			suffix = contents()[pending.emitted-pending.tool.bufferStart:]
		}
		pending.emitted = received
	}
	pending.callID, pending.isDone = callID, pending.isDone || observation.isDone
	if pending.kind == TextInput {
		retained = received - pending.emitted
	} else if pending.isDone && pending.emitted == received {
		retained = 0
	}
	transaction.toolBufferDelta += retained - pending.retainedBytes
	pending.retainedBytes = retained
	if delta != "" {
		pending.deltas = append(pending.deltas, delta)
		pending.deltaBytes += len(delta)
	}
	if transaction.toolUpdates == nil {
		transaction.toolUpdates = make(map[streamTrackKey]*pendingStreamTool)
	}
	transaction.toolUpdates[channel] = pending
	if hasNewCall {
		if transaction.toolCallUpdates == nil {
			transaction.toolCallUpdates = make(map[streamTrackKey]string)
		}
		transaction.toolCallUpdates[callKey] = key
		transaction.toolCallBytes += callBytes
	}
	if isNew {
		if err := transaction.reserveTrackChannel(key); err != nil {
			return plannedOutput{}, err
		}
	}
	return plannedLeaf(StringValue(suffix)), nil
}

func (transaction *packageStreamTransaction) commitTools(base *packageStreamPrimitives) {
	if len(transaction.toolUpdates) == 0 {
		return
	}
	if base.tools == nil {
		base.tools, base.toolCalls = make(map[streamTrackKey]*streamTrackedTool), make(map[streamTrackKey]string)
	}
	for key, pending := range transaction.toolUpdates {
		tool := pending.tool
		key.item = base.trackedItems[key.item].key
		if pending.retainedBytes == 0 {
			tool.input.Reset()
			tool.bufferStart = tool.text.Length() + pending.deltaBytes
		} else if pending.kind == TextInput && pending.emitted > tool.bufferStart {
			suffix := pending.contents("")[pending.emitted-tool.bufferStart:]
			tool.input.Reset()
			tool.input.WriteString(suffix)
			tool.bufferStart = pending.emitted
		} else {
			for _, delta := range pending.deltas {
				tool.input.WriteString(delta)
			}
		}
		for _, delta := range pending.deltas {
			tool.text.Append(delta)
		}
		if tool.callID != pending.callID {
			tool.callID = strings.Clone(pending.callID)
		}
		tool.isDone, tool.emitted = pending.isDone, pending.emitted
		base.tools[key] = tool
	}
	for key, item := range transaction.toolCallUpdates {
		base.toolCalls[streamTrackKey{channel: key.channel, item: strings.Clone(key.item)}] = strings.Clone(item)
	}
	base.toolBuffered += transaction.toolBufferDelta
}

// --- package_stream_validation.go ---

type packageStreamValidation struct {
	retention                                   streamReservation
	contract                                    *compiledPackageStreamContract
	target                                      Target
	direction                                   Direction
	limits                                      Limits
	entities                                    []map[string]*wireEntityState
	entityCount, openItems                      int
	identityBytes, snapshotBytes, bufferedBytes int
	slots                                       []Value
	slotBytes, pendingSlotBytes                 int
	hasPendingSlots                             bool
	identities                                  []string
	identityBindings                            []streamIdentityBindings
	identityKeys                                []map[string]bool
	identityItems                               int
	rangeItems, rangeBytes                      int
	entityIdentityKeys                          map[string]map[string]*wireEntityState
	accepted, delivered                         streamPosition
	hasPendingDelivery                          bool
	frameNumber, deliveredFrameNumber           uint64
	hasRejectedFrame                            bool
	frameClass                                  wireFrameClass
	frameHadResponse, frameHasSequence          bool
	frameResponseID                             string
	frameSequence                               int64
	entityOrder                                 []*wireEntityState
	budgetStorage                               evaluationBudget
	bindingsStorage                             [4]JSONOutput
}
type streamPosition struct {
	responseID                          string
	sequence                            int64
	hasSequence, hasStarted, isTerminal bool
	maxItemIndex                        int64
	hasItemIndex                        bool
}

func newPackageStreamValidation(contract *compiledPackageStreamContract, target Target, limits Limits) (*packageStreamValidation, error) {
	state := &packageStreamValidation{contract: contract, target: target, direction: target.Direction, limits: limits,
		identities: make([]string, len(contract.identities)), entities: make([]map[string]*wireEntityState, len(contract.namespaces))}
	if contract.state != nil {
		state.slots, state.slotBytes = contract.state.initial, contract.state.initialBytes
	}
	return state, nil
}
func (state *packageStreamValidation) consume(ctx context.Context, frame Value) error {
	return state.consumeInputView(ctx, newInputView(frame))
}
func (state *packageStreamValidation) consumeInputView(ctx context.Context, view *inputView) (err error) {
	if state.hasRejectedFrame {
		return state.issue("/", "rejected stream state cannot accept another frame", nil)
	}
	defer func() {
		state.pendingSlotBytes, state.hasPendingSlots = 0, false
		if err != nil {
			state.hasRejectedFrame = true
		}
	}()
	state.frameNumber++
	state.frameClass = wireFrameOrdinary
	prior := state.accepted
	frame := view.value
	state.budgetStorage = evaluationBudget{limits: state.limits, stepLimit: state.limits.Nodes}
	conditions := evaluation{ctx: ctx, input: frame, root: frame, context: view.context, inputView: view, valueReader: &view.borrowed, objectReader: view.objectReader(), streamSlots: state.slots,
		budget: &state.budgetStorage}
	conditions.observeDocument(ctx, state.direction)
	if state.contract.bindingSlots != 0 {
		if state.contract.bindingSlots <= len(state.bindingsStorage) {
			clear(state.bindingsStorage[:state.contract.bindingSlots])
			conditions.bindings = state.bindingsStorage[:state.contract.bindingSlots]
		} else {
			conditions.bindings = make([]JSONOutput, state.contract.bindingSlots)
		}
	}
	tag, err := state.readIdentity(state.contract.discriminator, state.fieldReader(conditions))
	if err != nil {
		return err
	}
	actions, exists := state.contract.events[tag]
	if !exists {
		return state.issue(state.contract.discriminator.path, "undeclared stream event tag", nil)
	}
	if err := state.bindIdentities(conditions); err != nil {
		return err
	}
	current := streamActionFrame{state: state, root: conditions, sequence: state.accepted.sequence, slots: state.slots, slotBytes: state.slotBytes}
	defer func() {
		if current.rt != nil {
			vmRuntimePool.Put(current.rt)
		}
	}()
	if err := current.consume(actions, conditions, ""); err != nil {
		return err
	}
	if !current.hasAction {
		return state.issue(state.contract.discriminator.path, "stream event does not match a declared action", nil)
	}
	state.accepted.sequence, state.accepted.hasSequence = current.sequence, state.accepted.hasSequence || current.hasSequence
	if current.hasStagedSlots {
		state.slots, state.slotBytes = current.slots, current.slotBytes
	}
	if err := state.commitRetention(); err != nil {
		return state.issue("/state", "stream owners exceed their shared budget", err)
	}
	state.hasPendingDelivery = state.direction == EncodeEvent
	state.frameHadResponse, state.frameResponseID = prior.hasStarted, prior.responseID
	state.frameHasSequence, state.frameSequence = current.hasSequence, current.sequence
	return nil
}
func (state *packageStreamValidation) checkActionPosition(action compiledPackageStreamEvent) error {
	if state.accepted.isTerminal && !action.canFollowTerminal {
		return state.boundaryIssue(action.diagnostic, state.contract.discriminator.path, "event arrived after the declared terminal", nil)
	}
	if action.action == wireStart && state.accepted.hasStarted && !action.isImplicit {
		return state.boundaryIssue(action.diagnostic, state.contract.discriminator.path, "stream started more than once", nil)
	}
	if action.action != wireStart && !action.canPrecedeResponse && !state.accepted.hasStarted {
		return state.boundaryIssue(action.diagnostic, state.contract.discriminator.path, "event requires a preceding stream start", nil)
	}
	return nil
}
func (state *packageStreamValidation) consumeAction(ctx context.Context, action compiledPackageStreamEvent, responseID string, read func(streamField) (Value, error), reader *valueReader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := state.checkClosedNamespaces(ctx, action); err != nil {
		return err
	}
	if action.frameClass != wireFrameOrdinary {
		if state.frameClass != wireFrameOrdinary && state.frameClass != action.frameClass {
			return state.issue(state.contract.discriminator.path, "frame declares conflicting classes", nil)
		}
		state.frameClass = action.frameClass
	}
	if action.action >= wireEntityStart && action.action <= wireEntityFinish {
		if err := state.consumeEntity(ctx, action, read, reader); err != nil {
			return err
		}
	} else {
		switch action.action {
		case wireFinish:
			if err := state.finishEntities(ctx, action); err != nil {
				return err
			}
		case wireFail:
			value, err := read(action.failure)
			if err != nil {
				return err
			}
			if value.IsZero() || value.IsNull() {
				return state.issue(action.failure.path, "failure event requires an error", nil)
			}
		}
	}
	if !action.isControl && !action.isResponseIndependent && state.accepted.responseID == "" && responseID != "" {
		if err := state.checkRetainedBytes(state.identityBytes+len(responseID), action.responseID.path); err != nil {
			return err
		}
		state.accepted.responseID = strings.Clone(responseID)
		state.identityBytes += len(responseID)
	}
	if action.action == wireStart {
		state.accepted.hasStarted = true
	}
	if action.action == wireFinish || action.action == wireFail || action.action == wireCancel {
		state.accepted.isTerminal = true
		// No payload-bearing action is valid after a terminal, including delivery retries.
		for _, entity := range state.entityOrder {
			entity.json.Reset()
			entity.array = nil
			entity.arrayBytes, entity.arrayNodes = 0, 0
		}
		state.bufferedBytes = 0
	}
	return nil
}
func (state *packageStreamValidation) retainedSlotBytes() int {
	if state.hasPendingSlots {
		return state.pendingSlotBytes
	}
	return state.slotBytes
}

func (state *packageStreamValidation) checkRetainedItems(additional int, path string) error {
	items := state.retainedItems() + additional
	if items > state.limits.StateItems {
		return state.issue(path, "stream retained state exceeds the item limit", resourceFailure("stream", "state_items", state.limits.StateItems, items))
	}
	return nil
}
func (state *packageStreamValidation) checkRetainedBytes(identityBytes int, path string) error {
	return state.checkRetainedState(identityBytes, state.snapshotBytes, path)
}
func (state *packageStreamValidation) checkRetainedState(identityBytes, snapshotBytes int, path string) error {
	return state.checkRetainedStateWithSlots(identityBytes, snapshotBytes, state.retainedSlotBytes(), path)
}
func (state *packageStreamValidation) checkRetainedStateWithSlots(identityBytes, snapshotBytes, slotBytes int, path string) error {
	retained := identityBytes + snapshotBytes + slotBytes + state.bufferedBytes + state.rangeBytes
	if retained <= state.limits.BufferBytes {
		return nil
	}
	metric, observed := "state_bytes", retained
	if identityBytes > state.limits.BufferBytes {
		metric, observed = "identity_bytes", identityBytes
	}
	return state.issue(path, "stream retained state exceeds the buffer limit", resourceFailure("stream", metric, state.limits.BufferBytes, observed))
}
func (state *packageStreamValidation) readResponseIdentity(field streamField, read func(streamField) (Value, error)) (string, error) {
	value, err := read(field)
	if err != nil {
		return "", err
	}
	if value.IsZero() && state.contract.canInheritResponseID && state.accepted.hasStarted {
		return state.accepted.responseID, nil
	}
	if state.contract.isResponseIDOptional && (value.IsZero() || value.IsNull() || value.IsString("")) {
		return state.accepted.responseID, nil
	}
	identity, err := state.readIdentityValue(value, field.path)
	if err != nil {
		return "", err
	}
	if state.accepted.hasStarted && state.accepted.responseID != "" && identity != state.accepted.responseID {
		return "", state.issue(field.path, "response identity changed", nil)
	}
	return identity, nil
}

func (state *packageStreamValidation) readIdentity(field streamField, read func(streamField) (Value, error)) (string, error) {
	value, err := read(field)
	if err != nil {
		return "", err
	}
	return state.readIdentityValue(value, field.path)
}

func (state *packageStreamValidation) readIdentityValue(value Value, path string) (string, error) {
	text, err := readString(value)
	if err != nil || text == "" {
		return "", state.issue(path, "stream identity must be a nonempty string", err)
	}
	return text, nil
}

func (state *packageStreamValidation) readCount(value Value, path string) (int64, error) {
	count, err := strconv.ParseInt(strings.TrimSpace(value.raw), 10, 64)
	if err != nil || count < 0 {
		return 0, state.issue(path, "stream counter must be a nonnegative integer", err)
	}
	return count, nil
}

func (state *packageStreamValidation) finish() error {
	if state.hasRejectedFrame {
		return state.issue("/", "rejected stream state cannot finish", nil)
	}
	if !state.accepted.isTerminal {
		return state.issue(state.contract.discriminator.path, "stream ended before its declared terminal", nil)
	}
	return nil
}
func (state *packageStreamValidation) issue(path, reason string, cause error) error {
	code := wireBoundaryCode(state.direction)
	var limit *ResourceLimitError
	if errors.As(cause, &limit) {
		code = LimitExceeded
	}
	return &ConversionError{Cause: cause, Issues: []ConversionIssue{{Code: code, Severity: SeverityError, Protocol: state.target.Protocol, Direction: state.direction, Stage: "wire.stream", Path: path, Reason: reason}}}
}
