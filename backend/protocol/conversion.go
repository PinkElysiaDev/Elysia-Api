package protocol

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// --- auxiliary_conversion.go ---

type ProtocolAuxiliaryDisposition struct {
	Disposition string `json:"disposition"`
	Path        string `json:"path"`
	Reason      string `json:"reason"`
}

type auxiliaryConversionOptions struct {
	CoreVersion    int                          `json:"coreVersion"`
	Target         Identity                     `json:"target"`
	EncoderHash    string                       `json:"encoderHash"`
	DecoderHash    string                       `json:"decoderHash"`
	PreserveNative bool                         `json:"preserveNative"`
	Disposition    ProtocolAuxiliaryDisposition `json:"auxiliary"`
}

func compileAuxiliaryOption(rule ConversionRule) (conversionOption, error) {
	if rule.Phase != ConversionEvent || rule.Expression != nil || rule.Path != "" || rule.Match.NodeKind != "" {
		return conversionOption{}, fmt.Errorf("auxiliary_event requires a complete event declaration")
	}
	var options auxiliaryConversionOptions
	if err := decodeContract(rule.Value.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	if options.CoreVersion != ProtocolCoreVersion || options.Target.DefinitionID == "" || options.EncoderHash == "" || options.DecoderHash == "" || options.Disposition.Disposition != "omit" || options.Disposition.Reason == "" {
		return conversionOption{}, fmt.Errorf("auxiliary_event requires a pinned target and an explicit omission reason")
	}
	if _, err := parsePointer(options.Disposition.Path); err != nil {
		return conversionOption{}, err
	}
	return conversionOption{raw: rule.Value, value: options}, nil
}

func (conversion *CompiledConversion) applyAuxiliaryDisposition(event *Event, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, options auxiliaryConversionOptions) (bool, error) {
	proof := event.auxiliary
	if proof == nil {
		return false, nil
	}
	if err := restoreAuxiliaryEvent(event, proof, nil, false); err != nil {
		return false, err
	}
	if options.Target != route.Target || proof.compiled.identity != route.Source || proof.direction != DecodeEvent || event.SchemaVersion != options.CoreVersion {
		return false, streamIssue(UnsupportedNative, "/native", "auxiliary disposition does not match the pinned route")
	}
	target := Target{Protocol: route.Target, Direction: EncodeEvent, Scope: route.Scope}
	if CanPreserveNative(event.Native.Source, target) {
		if options.PreserveNative && proof.compiled.native.Preserve && proof.compiled.mappings[EncodeEvent].definitionHash == options.EncoderHash && proof.compiled.mappings[DecodeEvent].definitionHash == options.DecoderHash && CheckScope(proof.scope, route.Scope) {
			return false, nil
		}
		return false, streamIssue(UnsupportedNative, options.Disposition.Path, "auxiliary replay requires equivalent mappings, native policy and scope")
	}
	if err := conversion.controlDiagnostic(rule, route, controlDiagnosticInfo{Kind: "degrade", Path: options.Disposition.Path, Attribution: "source"}, options.Disposition.Reason, sink); err != nil {
		return false, err
	}
	event.omittedAuxiliary = omitProtectedEvent(event, route, options.EncoderHash, options.DecoderHash)
	return true, nil
}

// An omission keeps detached identity scalars, never the source frame or its
// compiled plan. It is only called after a disposition has authorized loss.
func omitProtectedEvent(event *Event, route ConversionContext, encoderHash, decoderHash string) *omittedEventReceipt {
	event.ResponseID = Value{raw: strings.Clone(event.ResponseID.raw)}
	event.Sequence = Value{raw: strings.Clone(event.Sequence.raw)}
	proof := &omittedEventReceipt{source: event.Source, target: route.Target, scope: route.Scope, responseID: event.ResponseID, sequence: event.Sequence, encoderHash: encoderHash, decoderHash: decoderHash}
	event.Control, event.controlReceipt, event.auxiliary, event.Native, event.Type = nil, nil, nil, nil, MetadataUpdated
	return proof
}

// --- auxiliary_event.go ---

type sourceFrameReceipt struct {
	compiled    *Compiled
	contract    *compiledPackageStreamContract
	direction   Direction
	scope       Scope
	frame       Value
	limits      Limits
	class       wireFrameClass
	responseID  string
	hadResponse bool
	sequence    int64
	hasSequence bool
	frameNumber uint64
}

func (receipt *sourceFrameReceipt) checkLimits(limits Limits) error {
	// Source validation already proves equal or wider consumer budgets. Only
	// an independently narrower consumer needs to measure this immutable frame.
	if limits.BufferBytes >= receipt.limits.BufferBytes && limits.Nodes >= receipt.limits.Nodes && limits.Depth >= receipt.limits.Depth {
		return nil
	}
	return checkResourceValue(receipt.frame, limits, "wire")
}

type omittedEventReceipt struct {
	source      Identity
	target      Identity
	scope       Scope
	responseID  Value
	sequence    Value
	encoderHash string
	decoderHash string
}

func (compiled *Compiled) validateSourceFrame(ctx context.Context, direction Direction, frame Value, options EvaluationContext) (EvaluationContext, error) {
	if compiled.wireContracts[direction].packageStream == nil {
		return options, nil
	}
	var err error
	options, err = options.withSourceFrameView(frame)
	if err != nil {
		return options, err
	}
	if view := options.inputView; view.owns(frame) && view.frameReceipt() != nil {
		receipt := view.frameReceipt()
		if receipt.compiled == compiled && receipt.contract == compiled.wireContracts[direction].packageStream && receipt.direction == direction && receipt.scope == options.Scope {
			return options, nil
		}
	}
	if options.State == nil {
		return options, fmt.Errorf("frame decoding requires one EvaluationState per source stream")
	}
	key := sourceStreamKey{executionStateKey: executionStateKey{compiled: compiled, direction: direction}, scope: options.Scope}
	validator := options.State.sourceStreams[key]
	if validator == nil {
		if len(options.State.sourceStreams) >= compiled.limits.StateItems {
			return options, streamIssue(LimitExceeded, "/state", "source stream count exceeds the item limit")
		}
		var err error
		validator, err = compiled.newWireStreamValidation(direction, options.Scope)
		if err != nil {
			return options, err
		}
		if options.State.sourceStreams == nil {
			options.State.sourceStreams = make(map[sourceStreamKey]*WireStreamValidation)
		}
		options.State.sourceStreams[key] = validator
		if budget := options.State.retention.budget; budget != nil {
			if err := validator.bindStreamBudget(budget); err != nil {
				return options, err
			}
		}
	}
	if err := validator.consume(ctx, frame, options.inputView); err != nil {
		return options, err
	}
	return options, nil
}

func (receipt *sourceFrameReceipt) attach(event *Event) error {
	if !receipt.hadResponse || receipt.responseID == "" {
		return streamIssue(InvalidAssociation, "/responseId", "auxiliary events require an earlier response start")
	}
	owned := *receipt
	event.auxiliary = &owned
	return restoreAuxiliaryEvent(event, &owned, nil, false)
}

func hasAuxiliaryPayload(event Event) bool {
	return event.Control != nil || len(event.Metadata) != 0 || !event.SessionID.IsZero() || !event.ItemID.IsZero() || !event.ParentID.IsZero() || event.Collection != "" || !event.CallID.IsZero() || event.Index != nil || !event.Delta.IsZero() || event.Item != nil || event.Response != nil || event.Request != nil || event.Usage != nil || event.Media != nil || !event.Error.IsZero() || event.Unmapped != nil || len(event.UnmappedPaths) != 0
}

func restoreAuxiliaryEvent(event *Event, receipt *sourceFrameReceipt, omitted *omittedEventReceipt, normalized bool) error {
	if receipt == nil && omitted == nil {
		return nil
	}
	if hasAuxiliaryPayload(*event) {
		return streamIssue(UnsupportedNative, "/native", "auxiliary events cannot carry generation data or unmapped fields")
	}
	if omitted != nil {
		if err := restoreOmittedEvent(event, omitted); err != nil {
			return err
		}
		event.auxiliary, event.omittedAuxiliary = nil, omitted
		return nil
	}
	if event.Type != NativeEvent || event.Source != receipt.compiled.identity || event.Native == nil || !event.ResponseID.IsString(receipt.responseID) {
		return streamIssue(UnsupportedNative, "/native", "auxiliary source identity or native ownership changed")
	}
	if receipt.hasSequence {
		if !equalValues(event.Sequence, Value{raw: strconv.FormatInt(receipt.sequence, 10)}) {
			return streamIssue(InvalidAssociation, "/sequence", "auxiliary sequence differs from its source frame")
		}
	} else if !event.Sequence.IsZero() {
		return streamIssue(InvalidAssociation, "/sequence", "auxiliary event invented a source sequence")
	}
	if err := restoreReceiptNative(&event.Native, receipt, normalized); err != nil {
		return err
	}
	event.auxiliary, event.omittedAuxiliary = receipt, nil
	return nil
}

func isOmittedAuxiliaryEvent(event Event, target Target) bool {
	return matchesOmissionTarget(event.omittedAuxiliary, target) && restoreAuxiliaryEvent(&event, nil, event.omittedAuxiliary, false) == nil
}

func matchesOmissionTarget(proof *omittedEventReceipt, target Target) bool {
	return proof != nil && proof.target == target.Protocol && proof.encoderHash == target.eventEncoderHash && proof.decoderHash == target.eventDecoderHash && proof.scope == target.Scope && target.Direction == EncodeEvent
}

func restoreOmittedEvent(event *Event, proof *omittedEventReceipt) error {
	if hasAuxiliaryPayload(*event) || event.Type != MetadataUpdated || event.Native != nil || event.Source != proof.source || !equalValues(event.ResponseID, proof.responseID) || !equalValues(event.Sequence, proof.sequence) {
		return streamIssue(UnsupportedNative, "/native", "an omitted event cannot be repurposed")
	}
	return nil
}

func restoreReceiptNative(native **Native, receipt *sourceFrameReceipt, canNormalize bool) error {
	value := *native
	if value.RequestContext != nil || value.requestWorkspace != nil || value.Source != (Provenance{Protocol: receipt.compiled.identity, Direction: receipt.direction, Scope: receipt.scope}) {
		return streamIssue(UnsupportedNative, "/native", "validated frame ownership changed")
	}
	if value.Value != receipt.frame {
		if !canNormalize || compactValueString(value.Value.raw) != compactValueString(receipt.frame.raw) {
			return streamIssue(UnsupportedNative, "/native", "validated native frame changed")
		}
		copy := *value
		copy.Value = receipt.frame
		*native = &copy
	}
	return nil
}

// --- control_conversion.go ---

type ProtocolControlDisposition struct {
	Kinds       []string `json:"kinds"`
	Disposition string   `json:"disposition"`
	Path        string   `json:"path"`
	Reason      string   `json:"reason"`
}

type controlConversionOptions struct {
	CoreVersion int                        `json:"coreVersion"`
	Target      Identity                   `json:"target"`
	EncoderHash string                     `json:"encoderHash"`
	DecoderHash string                     `json:"decoderHash"`
	Control     ProtocolControlDisposition `json:"control"`
}

func (compiled *Compiled) compileControlDefault(declaration ProtocolConversionDefault) (ConversionRule, error) {
	if declaration.Phase != ConversionEvent || declaration.Steps != nil || declaration.Auxiliary != nil || declaration.Collection || declaration.Match.NodeKind != "" {
		return ConversionRule{}, fmt.Errorf("control disposition requires the event phase without steps, auxiliary disposition or collection")
	}
	encoder, hasEncoder := compiled.mappings[EncodeEvent]
	decoder, hasDecoder := compiled.mappings[DecodeEvent]
	if !hasEncoder || !hasDecoder {
		return ConversionRule{}, fmt.Errorf("control disposition requires paired event directions")
	}
	value, err := EncodeValue(controlConversionOptions{CoreVersion: compiled.CoreVersion(), Target: compiled.identity, EncoderHash: encoder.definitionHash, DecoderHash: decoder.definitionHash, Control: *declaration.Control})
	if err != nil {
		return ConversionRule{}, err
	}
	rule := ConversionRule{ID: declaration.ID, Order: declaration.Order, Enabled: declaration.Enabled, Phase: declaration.Phase, Match: declaration.Match, Action: "control_event", Value: value}
	_, err = compileControlEventOption(rule)
	return rule, err
}

func compileControlEventOption(rule ConversionRule) (conversionOption, error) {
	if rule.Phase != ConversionEvent || rule.Expression != nil || rule.Path != "" || rule.Match.NodeKind != "" {
		return conversionOption{}, fmt.Errorf("control_event requires a complete event declaration")
	}
	var options controlConversionOptions
	if err := decodeContract(rule.Value.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	if options.CoreVersion != ProtocolCoreVersion || options.Target.DefinitionID == "" || options.EncoderHash == "" || options.DecoderHash == "" || options.Control.Disposition != "omit" || options.Control.Reason == "" || len(options.Control.Kinds) == 0 {
		return conversionOption{}, fmt.Errorf("control_event requires a pinned target, declared kinds and an omission reason")
	}
	seen := make(map[string]bool, len(options.Control.Kinds))
	for _, kind := range options.Control.Kinds {
		if !definitionIdentifier.MatchString(kind) || seen[kind] {
			return conversionOption{}, fmt.Errorf("control_event requires unique nonempty kind identifiers")
		}
		seen[kind] = true
	}
	if _, err := parsePointer(options.Control.Path); err != nil {
		return conversionOption{}, err
	}
	return conversionOption{raw: rule.Value, value: options}, nil
}

func (conversion *CompiledConversion) applyControlEvent(event *Event, route ConversionContext, rule ConversionRule, sink *DiagnosticSink) (bool, error) {
	proof := event.controlReceipt
	if proof == nil {
		return false, nil
	}
	if err := restoreControlEvent(event, proof, nil, false); err != nil {
		return false, err
	}
	options, err := readConversionOption[controlConversionOptions](conversion, rule)
	if err != nil {
		return false, err
	}
	if options.Target != route.Target || proof.source.Protocol != route.Source || proof.source.Direction != DecodeEvent || event.SchemaVersion != options.CoreVersion {
		return false, streamIssue(UnsupportedNative, "/control", "control disposition does not match the pinned route")
	}
	if CanPreserveNative(event.Control.Source, Target{Protocol: route.Target, Direction: EncodeEvent}) || !slices.Contains(options.Control.Kinds, event.Control.Kind) {
		return false, nil
	}
	reason := fmt.Sprintf("provider frame %d: %s", proof.frameNumber, options.Control.Reason)
	if err := conversion.controlDiagnostic(rule, route, controlDiagnosticInfo{Kind: "degrade", Path: options.Control.Path, Attribution: "source"}, reason, sink); err != nil {
		return false, err
	}
	event.omittedControl = omitProtectedEvent(event, route, options.EncoderHash, options.DecoderHash)
	return true, nil
}

// --- control_evaluation.go ---

type controlEvaluationResources struct {
	budget       evaluationBudget
	reader       valueReader
	bindingSlots int
	bindings     []JSONOutput
	transport    Transport
	model        string
	isSameWire   bool
	observations map[string]fieldObservation
	context      Value
	objects      *planObjectReader
	contextReady bool
	vmRT         *vmRuntime
}

func (state *evaluation) controlVM() *vmRuntime {
	resources := state.control
	if resources == nil {
		return nil
	}
	if resources.vmRT == nil {
		resources.vmRT = vmRuntimePool.Get().(*vmRuntime)
	}
	return resources.vmRT
}

func (state *evaluation) ensureControlBindings() {
	if resources := state.control; resources != nil {
		if resources.bindings == nil && resources.bindingSlots != 0 {
			resources.bindings = make([]JSONOutput, resources.bindingSlots)
		}
		state.bindings = resources.bindings
	}
}

func (resources *controlEvaluationResources) readContext(pointer []string) (Value, error) {
	if !resources.contextReady {
		value, err := EncodeValue(struct {
			Transport    Transport                   `json:"transport"`
			Model        string                      `json:"model"`
			IsSameWire   bool                        `json:"isSameWire"`
			Observations map[string]fieldObservation `json:"observations,omitempty"`
		}{resources.transport, resources.model, resources.isSameWire, resources.observations})
		if err != nil {
			return Value{}, err
		}
		resources.context = value
		resources.objects = newPlanObjectReader(value, objectReuseReads)
		resources.contextReady = true
	}
	return readValuePointerWithObjectReader(resources.context, pointer, resources.reader.forParent(resources.context), resources.objects)
}

func readControlDocument(document any, pointer []string, cache *semanticCache) (JSONOutput, error) {
	switch current := document.(type) {
	case *Request:
		return readCoreRequestOutput(current, pointer, cache)
	case *Response:
		return readCoreResponseOutput(current, pointer, cache)
	case *Event:
		return readCoreEventOutput(current, pointer, cache)
	case *Node:
		return readCoreNode(*current, pointer, cache)
	case *ResponseMetadata:
		return readCoreResponseMetadata(*current, pointer, cache)
	case *Tool:
		return readCoreTool(*current, pointer, cache)
	default:
		panic("compiled control reader received a different core type")
	}
}

// --- control_event.go ---

type controlEventReceipt struct {
	kind            string
	payload         Value
	source          Provenance
	responseID      Value
	sequence        Value
	frameNumber     int64
	frameDigest     [sha256.Size]byte
	encoderHash     string
	decoderHash     string
	canReplayNative bool
}

func (receipt *sourceFrameReceipt) attachControl(event *Event, view *inputView) error {
	proof, err := receipt.issueControl(event.Control, event.Type, &event.ResponseID, &event.Sequence, view)
	if err != nil {
		return err
	}
	event.controlReceipt = proof
	return restoreControlEvent(event, proof, nil, false)
}

func (receipt *sourceFrameReceipt) issueControl(control *ControlState, kind EventType, responseID, sequence *Value, view *inputView) (*controlEventReceipt, error) {
	if kind != ControlUpdated || control == nil || control.Kind == "" || control.FrameNumber != 0 || control.Source.Protocol != receipt.compiled.identity || control.Source.Direction != receipt.direction || control.Source.Scope != receipt.scope {
		return nil, streamIssue(UnsupportedNative, "/control", "state frames require an isolated source-bound control value")
	}
	pointer, err := parsePointer(control.Source.Path)
	if err != nil {
		return nil, err
	}
	payload, err := readValuePointerWithin(receipt.frame, pointer, &view.owned)
	if err != nil {
		return nil, err
	}
	if payload.IsZero() || control.Payload.IsZero() || payload != control.Payload && compactValueString(payload.raw) != compactValueString(control.Payload.raw) {
		return nil, streamIssue(UnsupportedNative, "/control/payload", "control payload differs from its captured source location")
	}
	if !sequence.IsZero() && (!receipt.hasSequence || !equalValues(*sequence, Value{raw: strconv.FormatInt(receipt.sequence, 10)})) {
		return nil, streamIssue(InvalidAssociation, "/sequence", "control sequence differs from its source frame")
	}
	// State may wait behind another item. Retain only its selected payload and
	// detached identity scalars, never the backing frame or its read caches.
	control.Payload, control.FrameNumber = Value{raw: strings.Clone(payload.raw)}, int64(receipt.frameNumber)
	control.Kind, control.Source.Path = strings.Clone(control.Kind), strings.Clone(control.Source.Path)
	*responseID, *sequence = Value{raw: strings.Clone(responseID.raw)}, Value{raw: strings.Clone(sequence.raw)}
	proof := &controlEventReceipt{kind: control.Kind, payload: control.Payload, source: control.Source, responseID: *responseID, sequence: *sequence,
		frameNumber: control.FrameNumber, frameDigest: hashValueChunks(receipt.frame.raw), encoderHash: receipt.compiled.mappings[eventEncoder(receipt.direction)].definitionHash,
		decoderHash: receipt.compiled.mappings[receipt.direction].definitionHash, canReplayNative: receipt.compiled.native.Preserve}
	return proof, nil
}

func restoreControlEvent(event *Event, receipt *controlEventReceipt, omitted *omittedEventReceipt, canNormalize bool) error {
	if receipt == nil && omitted == nil {
		return nil
	}
	if omitted != nil {
		if err := restoreOmittedEvent(event, omitted); err != nil {
			return err
		}
		event.controlReceipt, event.omittedControl = nil, omitted
		return nil
	}
	control := event.Control
	withoutControl := *event
	withoutControl.Control = nil
	if hasAuxiliaryPayload(withoutControl) || event.Type != ControlUpdated || control == nil || event.Source != receipt.source.Protocol || control.Kind != receipt.kind || control.Source != receipt.source || control.FrameNumber != receipt.frameNumber || !equalValues(event.ResponseID, receipt.responseID) || !equalValues(event.Sequence, receipt.sequence) {
		return streamIssue(UnsupportedNative, "/control", "source control identity or isolated payload changed")
	}
	if control.Payload != receipt.payload {
		if !canNormalize || compactValueString(control.Payload.raw) != compactValueString(receipt.payload.raw) {
			return streamIssue(UnsupportedNative, "/control/payload", "source control payload changed")
		}
		copy := *control
		copy.Payload = receipt.payload
		event.Control = &copy
	}
	if event.Native != nil {
		if err := receipt.checkNative(event.Native); err != nil {
			return err
		}
	}
	event.controlReceipt, event.omittedControl = receipt, nil
	return nil
}

func (receipt *controlEventReceipt) checkNative(native *Native) error {
	source := receipt.source
	source.Path = ""
	if native.RequestContext != nil || native.requestWorkspace != nil || native.Source != source || hashValueChunks(native.Value.raw) != receipt.frameDigest {
		return streamIssue(UnsupportedNative, "/native", "control native value differs from its authenticated source frame")
	}
	return nil
}

func restoreProtectedEvent(event *Event, auxiliary *sourceFrameReceipt, omittedAuxiliary *omittedEventReceipt, control *controlEventReceipt, omittedControl *omittedEventReceipt, canNormalize bool) error {
	if err := restoreAuxiliaryEvent(event, auxiliary, omittedAuxiliary, canNormalize); err != nil {
		return err
	}
	return restoreControlEvent(event, control, omittedControl, canNormalize)
}

func isOmittedControlEvent(event Event, target Target) bool {
	return matchesOmissionTarget(event.omittedControl, target) && restoreControlEvent(&event, nil, event.omittedControl, false) == nil
}

// --- conversion_actions.go ---

type conversionAction struct {
	parseOption  func(Value) conversionOption
	name         string
	phases       []ConversionPhase
	valueSchema  map[string]any
	description  string
	isWholeValue bool
}

// Build fresh editor schemas so callers cannot mutate compiler constraints.
func conversionActionCatalog() []conversionAction {
	return []conversionAction{
		{name: "source_prelude", phases: []ConversionPhase{ConversionSourceEvent}, isWholeValue: true, description: "Normalize one declared source opening frame against the next frame before source lifecycle validation; strict mode rejects changes."},
		{name: "event_prelude", phases: []ConversionPhase{ConversionEvent}, isWholeValue: true, description: "Generate the pinned target's declared response header once when a source stream omits its opening event."},
		{name: "stream_disposition", phases: []ConversionPhase{ConversionEvent}, isWholeValue: true, description: "Authorize a loss explicitly requested by the pinned target event program, before encoding and transaction commit; strict mode rejects degradation."},
		{name: "continuation_recovery", phases: []ConversionPhase{ConversionRequest, ConversionResponse, ConversionEvent}, isWholeValue: true, description: "Project declared protected resources using host-authenticated recovery evidence and the target's explicit disposition."},
		{name: "control_event", phases: []ConversionPhase{ConversionEvent}, isWholeValue: true, description: "Apply a declared target disposition only to explicitly named, source-validated control kinds."},
		{name: "auxiliary_event", phases: []ConversionPhase{ConversionEvent}, isWholeValue: true, description: "Apply the target's declared disposition to a privately validated auxiliary source frame."},
		{name: "core_controls", phases: []ConversionPhase{ConversionRequest, ConversionResponse, ConversionEvent}, valueSchema: map[string]any{"type": "object", "required": []string{"coreVersion", "target", "mappingHash", "limits", "phase", "steps"}}, description: "Apply the selected mapping's declared typed field updates and dispositions without materializing the complete core document.", isWholeValue: true},
		{name: "set", phases: valueConversionPhases()},
		{name: "remove", phases: valueConversionPhases()},
		{name: "transform", phases: valueConversionPhases()},
		{name: "model_controls", phases: []ConversionPhase{ConversionRequest}, valueSchema: map[string]any{"type": "object", "required": []string{"coreVersion", "target", "policy"}}, description: "Apply declared model controls to typed request fields; retain binding overrides, ordered diagnostics and final constraints after authored rules.", isWholeValue: true},
		{name: "warn", phases: valueConversionPhases()},
		{name: "reject", phases: valueConversionPhases()},
		{name: "request_projection", phases: []ConversionPhase{ConversionRequest}, valueSchema: requestProjectionSchema(), description: "Apply the target Mapping’s declared request-field and cache-intent dispositions.", isWholeValue: true},
		{name: "buffer_node", phases: []ConversionPhase{ConversionEvent}},
		{name: "provider_signature", phases: []ConversionPhase{ConversionRequest}},
	}
}

func conversionPhases() []ConversionPhase {
	return append(valueConversionPhases(), ConversionSourceEvent)
}

func valueConversionPhases() []ConversionPhase {
	return []ConversionPhase{ConversionIngress, ConversionRequest, ConversionResponse, ConversionEvent, ConversionWire}
}

func conversionActionSchemas() (map[string]any, []string) {
	schemas := map[string]any{}
	var names []string
	for _, action := range conversionActionCatalog() {
		names = append(names, action.name)
		schema := map[string]any{"phases": action.phases}
		if action.valueSchema != nil {
			schema["value"] = action.valueSchema
		}
		if action.description != "" {
			schema["description"] = action.description
		}
		schemas[action.name] = schema
	}
	return schemas, names
}

func (action conversionAction) validate(rule ConversionRule) error {
	if !slices.Contains(action.phases, rule.Phase) {
		phases := make([]string, len(action.phases))
		for i, phase := range action.phases {
			phases[i] = string(phase)
		}
		return fmt.Errorf("%s requires %s phase", action.name, strings.Join(phases, " or "))
	}
	if action.isWholeValue && rule.Match.NodeKind != "" {
		return fmt.Errorf("%s matches the complete semantic value, not an individual node", action.name)
	}
	switch action.name {
	case "core_controls":
		return validateCoreControlRule(rule)
	case "request_projection":
		var options requestProjectionOptions
		if err := decodeContract(rule.Value.Bytes(), &options); err != nil || options.Core == nil {
			return fmt.Errorf("request_projection requires a declared core projection")
		}
	case "provider_signature":
		if rule.Match.NodeKind != ToolCallNode || rule.Match.TargetFamily == "" {
			return fmt.Errorf("provider_signature requires a request tool_call rule with an explicit target family")
		}
		_, err := ProviderSignatureValue(rule.Value)
		return err

	}
	return nil
}

// --- conversion_apply.go ---

func (c *CompiledConversion) Request(ctx context.Context, request *Request, route ConversionContext, sink *DiagnosticSink) (*Request, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request == nil {
		request = &Request{}
	}
	if request.continuationInput != nil && !request.continuationsAccepted {
		return nil, operationMetadataError("/continuation", "selected continuation carriers have not been authenticated")
	}
	if c == nil {
		owned := normalizeDocumentMapping(ctx, request, semanticLimits(DefaultLimits()))
		restoreNativeWire(request.Native, owned.Native)
		return owned, nil
	}
	limits := c.phaseLimits(ctx, ConversionRequest)
	// Fast Path: Same-protocol clean native-decoded request with default policy.
	if c.sameProtoNativeReq && route.ownedInput && request.nativeProof != nil && request.nativeProof.cleanSameProtoConv &&
		route.Source == route.Target && route.Source == c.sameProtoTarget &&
		route.Reasoning == nil && request.Reasoning == nil &&
		len(request.Cache) == 0 && len(request.Resources) == 0 && request.ToolChoice.IsZero() &&
		!request.OutputLimitDefault &&
		request.Parameters["safety"].IsZero() && request.Parameters["outputConstraint"].IsZero() &&
		request.Parameters["store"].IsZero() && request.Parameters["responses_include"].IsZero() &&
		request.Parameters["parallel_tool_calls"].IsZero() &&
		limits.BufferBytes >= request.nativeProof.limits.BufferBytes &&
		limits.Nodes >= request.nativeProof.limits.Nodes &&
		limits.Depth >= request.nativeProof.limits.Depth &&
		ctx.Value(materializationTraceKey{}) == nil {
		if co := request.ClientOutput; co != nil && co.ResponsesStorage != nil && !co.ResponsesStorage.Requested && !co.ResponsesStorage.RequestedUnknown {
			canBypass := true
			if c.sameProtoModelPolicy != nil {
				cap, err := c.sameProtoModelPolicy.resolveReasoning(ctx, route.Model, nil, c.limits)
				if err != nil || cap.DefaultMode != "" || cap.DefaultEffort != "" {
					canBypass = false
				} else if cap.MaxOutputTokens > 0 {
					maxVal, ok := request.Parameters["max_output_tokens"]
					if !ok {
						canBypass = false
					} else if n, ok := NativeParseInt64(maxVal.raw); !ok || n <= 0 || n > cap.MaxOutputTokens {
						canBypass = false
					}
				}
			}
			if canBypass {
				co.ResponsesStorage.Effective = false
				co.ResponsesStorage.EffectiveUnknown = false
				applyClientOutputSettings(request, c.Policy.Usage)
				return request, nil
			}
		}
	}
	var owned *Request
	var checkedLimits Limits
	var contextValid bool
	if route.ownedInput && request.nativeProof != nil &&
		limits.BufferBytes >= request.nativeProof.limits.BufferBytes &&
		limits.Nodes >= request.nativeProof.limits.Nodes &&
		limits.Depth >= request.nativeProof.limits.Depth {
		owned = request
		checkedLimits = limits
		contextValid = true
	} else {
		if err := checkDocumentSemantic(ctx, request, limits); err != nil {
			return nil, resourceIssue(err, route.Source, DecodeRequest, "conversion.request")
		}
		owned = normalizeDocumentMapping(ctx, request, limits)
		owned.nativeProof = request.nativeProof
		checkedLimits = limits
	}
	var stateCache *semanticCache
	if owner := documentMetricsOwner(ctx); owner != nil {
		owner.mu.Lock()
		stateCache = owner.cloneFactsCache(limits)
		owner.mu.Unlock()
	}
	if stateCache == nil {
		stateCache = &semanticCache{limits: limits}
	}
	state := conversionState{document: owned, limits: limits, isStrict: true, needsEncoding: true, contextValid: contextValid, checkedLimits: checkedLimits, cache: stateCache}
	for _, phase := range []ConversionPhase{ConversionIngress, ConversionRequest} {
		if _, err := c.applyConversionState(ctx, phase, Value{}, route, sink, &state, false); err != nil {
			return nil, err
		}
	}
	if err := state.load(ConversionRequest, true); err != nil {
		return nil, candidateFailure(err)
	}
	result := state.document.(*Request)
	if state.mutated {
		result.nativeProof = nil
	}
	result.inheritContinuations(request)
	restoreNativeWire(request.Native, result.Native)
	applyClientOutputSettings(result, c.Policy.Usage)
	return result, nil
}

func applyClientOutputSettings(request *Request, settings *ConversionUsageSettings) {
	if settings == nil {
		return
	}
	if request.ClientOutput == nil {
		request.ClientOutput = &ClientOutput{}
	}
	output := request.ClientOutput
	output.CollectUsage = settings.CollectUpstreamUsage
	if settings.DefaultIncludeUsage && output.IncludeUsage == nil {
		includeUsage := true
		output.IncludeUsage = &includeUsage
	}
}

func (c *CompiledConversion) Response(ctx context.Context, response *Response, route ConversionContext, sink *DiagnosticSink) (*Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if response == nil {
		response = &Response{}
	}
	limits := semanticLimits(DefaultLimits())
	if c != nil {
		limits = c.phaseLimits(ctx, ConversionResponse)
		// Fast Path: Same-protocol clean native-decoded response with default policy.
		if c.sameProtoNativeResp && route.ownedInput && response.nativeProof != nil && response.nativeProof.cleanSameProtoConv &&
			route.Source == route.Target && route.Source == c.sameProtoTarget &&
			(route.Transport == "" || route.Transport == HTTPJSON) &&
			!response.Model.IsZero() && response.Error.IsZero() && len(response.Metadata) == 0 &&
			limits.BufferBytes >= response.nativeProof.limits.BufferBytes &&
			limits.Nodes >= response.nativeProof.limits.Nodes &&
			limits.Depth >= response.nativeProof.limits.Depth &&
			ctx.Value(materializationTraceKey{}) == nil {
			return response, nil
		}
	}
	var owned *Response
	var checkedLimits Limits
	if route.ownedInput && response.nativeProof != nil &&
		limits.BufferBytes >= response.nativeProof.limits.BufferBytes &&
		limits.Nodes >= response.nativeProof.limits.Nodes &&
		limits.Depth >= response.nativeProof.limits.Depth {
		owned = response
		checkedLimits = limits
	} else {
		if err := checkDocumentSemantic(ctx, response, limits); err != nil {
			return nil, err
		}
		owned = normalizeDocumentMapping(ctx, response, limits)
		owned.nativeProof = response.nativeProof
		checkedLimits = limits
	}
	bindRangeAssociations(owned)
	var stateCache *semanticCache
	if owner := documentMetricsOwner(ctx); owner != nil {
		owner.mu.Lock()
		stateCache = owner.cloneFactsCache(limits)
		owner.mu.Unlock()
	}
	if stateCache == nil {
		stateCache = &semanticCache{limits: limits}
	}
	state := conversionState{document: owned, isStrict: true, needsEncoding: true, checkedLimits: checkedLimits, cache: stateCache, limits: limits}
	if _, err := c.applyConversionState(ctx, ConversionResponse, Value{}, route, sink, &state, false); err != nil {
		return nil, err
	}
	if err := state.load(ConversionResponse, true); err != nil {
		return nil, err
	}
	result := state.document.(*Response)
	if state.mutated {
		result.nativeProof = nil
	}
	inheritResponseRangeOrigin(response, result)
	restoreNativeWire(response.Native, result.Native)
	if source, target := response.Native, result.Native; source != nil && target != nil &&
		source.Source == target.Source && spanIdentity(source.Value.raw) == spanIdentity(target.Value.raw) &&
		source.RequestContext == nil && target.RequestContext == nil {
		target.responseSnapshot = source.responseSnapshot
	}
	return result, nil
}

func (c *CompiledConversion) Event(ctx context.Context, event Event, route ConversionContext, sink *DiagnosticSink) (result Event, err error) {
	if event.prelude != nil && (c == nil || event.prelude.PolicyHash != c.Hash || event.prelude.Protocol != route.Target) {
		return Event{}, streamIssue(InvalidAssociation, "/response", "generated response header belongs to a different target policy")
	}
	origin := event.rangeOrigin
	defer func() {
		if err == nil {
			restoreNativeWire(event.Native, result.Native)
		}
		if err == nil && event.prelude != nil {
			sink.Add(*event.prelude)
		}
		if err == nil && event.SchemaVersion == ProtocolCoreVersion {
			inheritResponseRangeOrigin(event.Response, result.Response)
			if origin == nil && !sameEventRangeInput(&event, &result) {
				origin = captureEventRangeOrigin(event)
			}
			result.rangeOrigin = origin
		}
	}()
	entity := event.continuation
	if entity == nil {
		return c.convertEvent(ctx, event, route, sink)
	}
	route.continuationEvent = &continuationEventObservation{original: event, entity: entity}
	result, err = c.convertEvent(ctx, event, route, sink)
	if err != nil {
		return Event{}, err
	}
	if !sameContinuationEvent(event, result) {
		entity.isChanged = true
		if entity.isRecovering {
			return Event{}, operationMetadataError("/continuation", "conversion changed content bound to authenticated continuation")
		}
	}
	result.continuation = entity
	return result, nil
}

func restoreNativeWire(original, converted *Native) {
	if original != nil && converted != nil && original.Source == converted.Source && equalValues(original.Value, converted.Value) {
		converted.Value = original.Value
	}
}

func (c *CompiledConversion) convertEvent(ctx context.Context, event Event, route ConversionContext, sink *DiagnosticSink) (Event, error) {
	if event.auxiliary != nil || event.omittedAuxiliary != nil || event.controlReceipt != nil || event.omittedControl != nil {
		return c.convertProtectedEvent(ctx, event, route, sink)
	}
	if err := ctx.Err(); err != nil {
		return Event{}, err
	}
	if c != nil {
		budget := c.phaseLimits(ctx, ConversionEvent)
		var owned Event
		var checkedLimits Limits
		cache := semanticCache{limits: budget}
		if route.ownedInput && event.nativeDecoded && event.Item == nil && event.Response == nil && event.Request == nil && event.Usage == nil && event.Media == nil && len(event.Metadata) == 0 && len(event.Delta.raw) <= budget.BufferBytes {
			owned = event
			checkedLimits = budget
			if (len(c.phases[ConversionEvent]) == 0 && route.frameUsage.isEmpty()) ||
				(c.cleanDeltaEventNoop && event.Type == ItemDelta && event.Error.IsZero() && event.Unmapped == nil &&
					route.Target == c.eventTarget && route.frameUsage.isEmpty() &&
					ctx.Value(materializationTraceKey{}) == nil) {
				return owned, nil
			}
		} else {
			if err := checkSemanticValue(event, budget); err != nil {
				return Event{}, conversionPolicyResourceError(c, ConversionEvent, DecodeEvent, ConversionRule{}, route, err)
			}
			owned = cloneCoreEvent(event)
			normalizeCoreEvent(&owned, &cache)
			bindRangeAssociations(&owned)
			checkedLimits = budget
			if len(c.phases[ConversionEvent]) == 0 && route.frameUsage == nil {
				return owned, nil
			}
		}
		state := conversionState{document: &owned, isStrict: true, needsEncoding: true, checkedLimits: checkedLimits, cache: &cache}
		if _, err := c.applyConversionState(ctx, ConversionEvent, Value{}, route, sink, &state, false); err != nil {
			return Event{}, err
		}
		if err := state.load(ConversionEvent, true); err != nil {
			return Event{}, err
		}
		return *state.document.(*Event), nil
	}
	limits := semanticLimits(DefaultLimits())
	if err := checkSemanticValue(event, limits); err != nil {
		return Event{}, err
	}
	owned := cloneCoreEvent(event)
	cache := semanticCache{limits: limits}
	normalizeCoreEvent(&owned, &cache)
	return owned, nil
}

func (conversion *CompiledConversion) applyPolicyAuxiliary(event *Event, route ConversionContext, rule ConversionRule, sink *DiagnosticSink) (bool, error) {
	options, err := readConversionOption[auxiliaryConversionOptions](conversion, rule)
	if err != nil {
		return false, err
	}
	return conversion.applyAuxiliaryDisposition(event, route, rule, sink, options)
}

func (conversion *CompiledConversion) convertProtectedEvent(ctx context.Context, event Event, route ConversionContext, sink *DiagnosticSink) (Event, error) {
	if err := restoreProtectedEvent(&event, event.auxiliary, event.omittedAuxiliary, event.controlReceipt, event.omittedControl, false); err != nil {
		return Event{}, err
	}
	if conversion == nil {
		return event, nil
	}
	limits := conversion.phaseLimits(ctx, ConversionEvent)
	if err := checkSemanticValue(event, limits); err != nil {
		return Event{}, conversionPolicyResourceError(conversion, ConversionEvent, DecodeEvent, ConversionRule{}, route, err)
	}
	// Source frames keep opaque immutable values. Only their small headers
	// need ownership; normalizing the native body would destroy byte replay.
	if event.Native != nil {
		native := *event.Native
		event.Native = &native
	}
	if event.Control != nil {
		control := *event.Control
		event.Control = &control
	}
	state := conversionState{document: &event, limits: limits, isStrict: true, needsEncoding: true, cache: &semanticCache{limits: limits}, auxiliary: event.auxiliary, omittedAuxiliary: event.omittedAuxiliary, control: event.controlReceipt, omittedControl: event.omittedControl}
	if _, err := conversion.applyConversionState(ctx, ConversionEvent, Value{}, route, sink, &state, false); err != nil {
		return Event{}, err
	}
	if err := state.load(ConversionEvent, true); err != nil {
		return Event{}, err
	}
	result := *state.document.(*Event)
	if err := restoreProtectedEvent(&result, state.auxiliary, state.omittedAuxiliary, state.control, state.omittedControl, false); err != nil {
		return Event{}, err
	}
	return result, nil
}

// --- conversion_cache_projection.go ---

func (c *CompiledConversion) projectCacheIntentGroup(ctx context.Context, request *Request, content requestCacheRegions, route ConversionContext, rule ConversionRule, plan *compiledRequestProjection, sink *DiagnosticSink, budget *evaluationBudget) error {
	if content == nil && !hasRequestCacheIntents(request) {
		return nil
	}
	return walkRequestCaches(request, content, func(intents *[]CacheIntent, at diagnosticPath) error {
		kept := 0
		for index, intent := range *intents {
			shouldDrop := false
			for _, effect := range plan.effects {
				isMatch, err := matchCacheDisposition(ctx, intent, effect, budget)
				if err != nil {
					return err
				}
				if !isMatch {
					continue
				}
				path := at.index(index).String()
				if intent.Kind == "resource" || intent.Resource != nil {
					return c.requestProjectionError(rule, route, path, UnsupportedCapability, "cache resources require an explicit target representation and cannot be omitted by cache disposition")
				}
				switch intent.Kind {
				case "key", "retention", "breakpoint", "mode", "options.ttl", "prewarm":
				default:
					return c.requestProjectionError(rule, route, path+"/kind", InvalidInput, "unknown cache intent cannot be omitted by cache disposition")
				}
				if plan.native && request.Native != nil && CanPreserveNative(request.Native.Source, Target{Protocol: plan.target, Direction: EncodeRequest}) {
					return c.requestProjectionError(rule, route, path, UnsupportedNative, "cache disposition cannot prove that same-wire native replay will not restore the omitted field")
				}
				if effect.kind == "default" {
					c.normalized(rule, route, path, effect.reason, sink)
				} else if err := c.issueSeverity(rule, ConversionRequest, route, path, effect.reason, sink, true, effect.severity); err != nil {
					return err
				}
				shouldDrop = true
				break
			}
			if !shouldDrop {
				(*intents)[kept] = intent
				kept++
			}
		}
		if kept != len(*intents) {
			clear((*intents)[kept:])
			*intents = (*intents)[:kept]
		}
		return nil
	})
}

// --- conversion_context.go ---

func validateRequestContext(request *Request) error {
	if request == nil {
		return nil // CheckRequest reports the missing semantic document.
	}
	if requestContextUnchanged(request) {
		return nil
	}
	return validateRegionalRequestContext(request, nil, nil)
}

func validateRegionalRequestContext(request *Request, caches requestCacheRegions, results func() error) error {
	if err := validateRequestIntentRegions(request, caches); err != nil {
		return err
	}
	if results == nil {
		results = func() error { return validateToolResultErrors(request.Content, "/content") }
	}
	if err := results(); err != nil {
		return err
	}
	if request.Reasoning != nil && request.Reasoning.Interleaved && len(request.Tools) == 0 {
		return streamIssue(InvalidInput, "/reasoning/interleaved", "interleaved thinking requires tools")
	}
	if err := ValidateReasoningIntent(request.Reasoning); err != nil {
		return err
	}
	return validateOutputConstraint(request.Parameters["outputConstraint"])
}

// Validate before routing so an unsupported native reference is not reported as
// an ambiguous account or a generic resource capability error. This never adds
// sessions capability to a definition or its model binding.

func (c *CompiledConversion) normalized(rule ConversionRule, route ConversionContext, at, reason string, sink *DiagnosticSink) {
	direction := map[ConversionPhase]Direction{ConversionIngress: DecodeRequest, ConversionRequest: EncodeRequest, ConversionResponse: EncodeResponse, ConversionEvent: EncodeEvent}[rule.Phase]
	sink.Add(ConversionIssue{Code: ConversionNormalized, Severity: SeverityInfo, Fidelity: "preserved",
		Protocol: route.Target, Direction: direction, Stage: "conversion." + string(rule.Phase), Path: at, Reason: reason,
		RuleID: rule.ID, PolicyHash: c.Hash, PolicyRevision: c.RuleRevisions[rule.ID], Evidence: c.Origins[rule.ID]})
}

// --- conversion_evaluate.go ---

func (c *CompiledConversion) ProjectSemanticValue(ctx context.Context, phase ConversionPhase, input Value, route ConversionContext, sink *DiagnosticSink) (Value, error) {
	switch phase {
	case ConversionIngress, ConversionRequest, ConversionResponse, ConversionEvent:
		return c.applyConversionState(ctx, phase, input, route, sink, nil, true)
	case ConversionSourceEvent:
		return Value{}, operationMetadataError("/phase", "source_event requires a source normalizer bound to its decoder")
	default:
		return Value{}, streamIssue(InvalidInput, "/phase", "expected a semantic conversion phase")
	}
}

func (c *CompiledConversion) applyConversionState(ctx context.Context, phase ConversionPhase, input Value, route ConversionContext, sink *DiagnosticSink, state *conversionState, returnValue bool) (output Value, resultErr error) {
	var activeRule ConversionRule
	defer func() {
		direction := DecodeRequest
		if phase == ConversionResponse {
			direction = DecodeResponse
		}
		if phase == ConversionEvent {
			direction = DecodeEvent
		}
		if phase == ConversionWire {
			direction = EncodeRequest
			if route.ResponseWire {
				direction = EncodeResponse
			}
		}
		resultErr = resourceIssue(resultErr, route.Source, direction, "conversion."+string(phase))
		var failure *ResourceLimitError
		var conversion *ConversionError
		if errors.As(resultErr, &failure) && errors.As(resultErr, &conversion) && c != nil {
			for i := range conversion.Issues {
				conversion.Issues[i].RuleID = activeRule.ID
				conversion.Issues[i].PolicyHash = c.Hash
				conversion.Issues[i].PolicyRevision = c.RuleRevisions[activeRule.ID]
				conversion.Issues[i].Evidence = c.Origins[activeRule.ID]
			}
		}
	}()
	if c == nil {
		return input, nil
	}
	if err := ctx.Err(); err != nil {
		return Value{}, err
	}
	limits := c.phaseLimits(ctx, phase)
	if phase == ConversionWire && !route.ResponseWire {
		limits = requestLimits(ctx, c.limits, c.Policy.Limits != nil)
	}
	if state == nil {
		state = &conversionState{wire: input, limits: limits}
	}
	state.limits = limits
	if state.document == nil {
		if err := checkResourceValue(input, limits, "semantic"); err != nil {
			return Value{}, err
		}
	} else if state.checkedLimits != limits {
		if err := state.cache.check(state.document, limits); err != nil {
			return Value{}, err
		}
		state.checkedLimits = limits
	}
	if err := state.validateContext(phase); err != nil {
		return Value{}, err
	}
	if phase == ConversionEvent && route.frameUsage != nil {
		facts := route.frameUsage
		if facts.source != route.Source || facts.target != route.Target || facts.scope != route.Scope {
			return Value{}, operationMetadataError("/frame/usage", "frame usage belongs to a different route or scope")
		}
		if err := state.load(phase, true); err != nil {
			return Value{}, err
		}
		var err error
		// Select before target rules can replace the response's presentation ID.
		route.selectedFrameUsage, err = facts.forEvent(*state.document.(*Event))
		if err != nil {
			return Value{}, err
		}
	}
	value := input
	var modelControls *modelControlExecution
	for _, rule := range c.phases[phase] {
		activeRule = rule
		if err := ctx.Err(); err != nil {
			return Value{}, err
		}
		var err error
		if state.accepts(phase, rule) {
			err = state.apply(ctx, c, phase, rule, route, sink)
			if err != nil {
				return Value{}, err
			}
			if state.resolvedModelControls != nil {
				modelControls, state.resolvedModelControls = state.resolvedModelControls, nil
			}
			continue
		}
		value, err = state.flush()
		if err != nil {
			return Value{}, err
		}
		associations := captureRangeAssociations(state.document)
		switch {
		case rule.Match.NodeKind != "":
			value, err = c.applyNodeRule(ctx, phase, value, route, sink, rule)
		default:
			if rule.Match.matches(route, value) {
				value, err = c.applyRule(ctx, phase, value, route, sink, rule)
			}
		}
		if err != nil {
			return Value{}, err
		}
		if err = checkResourceValue(value, limits, "semantic"); err != nil {
			return Value{}, err
		}
		*state = conversionState{wire: value, limits: limits, mutated: true, auxiliary: state.auxiliary, omittedAuxiliary: state.omittedAuxiliary, control: state.control, omittedControl: state.omittedControl, rangeAssociations: associations}
		if len(associations) != 0 {
			if err := state.load(phase, true); err != nil {
				return Value{}, err
			}
		}
		if phase == ConversionEvent && (state.auxiliary != nil || state.omittedAuxiliary != nil || state.control != nil || state.omittedControl != nil) {
			if err := state.load(phase, true); err != nil {
				return Value{}, err
			}
		}
	}
	if returnValue {
		var flushErr error
		value, flushErr = state.flush()
		if flushErr != nil {
			return Value{}, flushErr
		}
	}
	if err := state.validateContext(phase); err != nil {
		return Value{}, candidateFailure(err)
	}
	// Later authored rules must not invalidate the resolved target controls.
	if modelControls != nil {
		if err := state.load(ConversionRequest, false); err != nil {
			return Value{}, err
		}
		if err := modelControls.apply(ctx, c, state.document.(*Request), route, sink, modelControls.plan.checks, false); err != nil {
			return Value{}, candidateFailure(err)
		}
		if err := modelControls.validateFinalCore(state.document.(*Request)); err != nil {
			return Value{}, candidateFailure(err)
		}
		if request := state.document.(*Request); request.Reasoning != nil {
			if err := modelControls.apply(ctx, c, request, route, sink, modelControls.plan.renderChecks, false); err != nil {
				return Value{}, candidateFailure(err)
			}
		}
	}
	return value, ctx.Err()
}

// JSON-dependent matches and authored operations retain the original boundary.
// Contiguous built-in actions use applyRequestObject on an owned document.

func (c *CompiledConversion) applyRule(ctx context.Context, phase ConversionPhase, input Value, route ConversionContext, sink *DiagnosticSink, rule ConversionRule) (Value, error) {
	value := input
	var err error
	switch rule.Action {
	case "warn", "reject":
		err = c.issue(rule, phase, route, rule.Path, rule.Reason, sink, false)
	case "set", "remove":
		op := SetValue
		if rule.Action == "remove" {
			ptr, _ := parsePointer(rule.Path)
			old, e := readValuePointer(value, ptr)
			if e != nil {
				return Value{}, e
			}
			if old.IsZero() {
				return value, nil
			}
			op = DeleteValue
		}
		limits := c.phaseLimits(ctx, phase)
		if phase == ConversionWire && !route.ResponseWire {
			limits = requestLimits(ctx, c.limits, c.Policy.Limits != nil)
		}
		value, err = ApplyMutations(value, []Mutation{{Op: op, Path: rule.Path, Value: rule.Value}}, limits)
		if err == nil && value != input {
			err = c.issue(rule, phase, route, rule.Path, "explicit field conversion: "+rule.Action, sink, true)
		}
	case "transform":
		contextValue, _ := EncodeValue(route)
		state := evaluation{ctx: ctx, input: value, root: value, context: contextValue, budget: &evaluationBudget{limits: c.ruleLimits(ctx, phase, route), stepLimit: c.limits.Nodes}}
		state.observeDocument(ctx, controlDirection(phase, false))
		value, err = c.expressionCode[rule.ID].evaluate(state)
		if err == nil && value != input {
			err = c.issue(rule, phase, route, rule.Path, "explicit expression conversion changed semantic or wire fields", sink, true)
		}
	}
	if err == nil {
		err = protectConversionProvenance(input, value)
	}
	return value, err
}

// Only semantic node locations are traversed; tool arguments and arbitrary user
// JSON cannot masquerade as nodes or influence the restoration authority.
func (c *CompiledConversion) applyNodeRule(ctx context.Context, phase ConversionPhase, input Value, route ConversionContext, sink *DiagnosticSink, rule ConversionRule) (Value, error) {
	var document any
	switch phase {
	case ConversionIngress, ConversionRequest:
		document = &Request{}
	case ConversionResponse:
		document = &Response{}
	case ConversionEvent:
		document = &Event{}
	default:
		return Value{}, fmt.Errorf("node rules require a semantic phase")
	}
	if err := decodeContract(input.Bytes(), document); err != nil {
		return Value{}, err
	}
	if _, err := c.applyNodeObject(ctx, phase, document, route, sink, rule, nil); err != nil {
		return Value{}, err
	}
	return encodeSemanticWithin(document, c.phaseLimits(ctx, phase))
}

func (c *CompiledConversion) applyNodeObject(ctx context.Context, phase ConversionPhase, document any, route ConversionContext, sink *DiagnosticSink, rule ConversionRule, cache *semanticCache) (bool, error) {
	changed := false
	var visit func([]Node, string) error
	visit = func(nodes []Node, base string) error {
		for i := range nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := &nodes[i]
			at := fmt.Sprintf("%s/%d", base, i)
			// Unmatched nodes still have the same resource/encoding contract, but
			// built-in actions do not need a JSON copy of every ancestor subtree.
			if err := cache.check(n, c.phaseLimits(ctx, phase)); err != nil {
				return err
			}
			var v Value
			isBuiltin := rule.Action == "provider_signature"
			isMatch := false
			if rule.Match.NodeKind == "" || rule.Match.NodeKind == n.Kind {
				if isBuiltin {
					isMatch = rule.Match.matchesSemantic(route, n)
				} else {
					var err error
					v, err = EncodeValue(n)
					if err != nil {
						return err
					}
					isMatch = rule.Match.matches(route, v)
				}
			}
			if isMatch {
				if rule.Action == "provider_signature" && !HasSignature(*n) {
					if !c.VerifiedProviderRules[rule.ID] {
						return streamIssue(VerificationRequired, at+"/resources", "provider signature compatibility value requires verification for this policy, protocol revision, account and model")
					}
					signature, err := ProviderSignatureValue(rule.Value)
					if err != nil {
						return err
					}
					if err := c.issue(rule, phase, route, at+"/resources", "upstream-verified compatibility signature substituted for missing original state", sink, true); err != nil {
						return err
					}
					n.Resources = append(n.Resources, Resource{Kind: "signature", ID: signature, Scope: route.Scope})
					n.Source = &Provenance{Protocol: route.Target, Direction: DecodeResponse, Scope: route.Scope}
					n.Native = nil
					changed = true
				} else if rule.Action == "warn" || rule.Action == "reject" {
					if err := c.issue(rule, phase, route, rule.Path, rule.Reason, sink, false); err != nil {
						return err
					}
				} else if !isBuiltin {
					out, err := c.applyRule(ctx, phase, v, route, sink, rule)
					if err != nil {
						return err
					}
					var updated Node
					if err := decodeContract(out.Bytes(), &updated); err != nil {
						return err
					}
					*n = updated
					changed = true
				}
			}
			if err := visit(n.Children, at+"/children"); err != nil {
				return err
			}
			if err := visit(n.ReasoningContent, at+"/reasoningContent"); err != nil {
				return err
			}
		}
		return nil
	}

	switch subject := document.(type) {
	case *Request:
		if err := visit(subject.Content, "/content"); err != nil {
			return false, err
		}
		return changed, nil
	case *Response:
		if err := visit(subject.Content, "/content"); err != nil {
			return false, err
		}
		return changed, nil
	case *Event:
		if subject.Item != nil {
			nodes := []Node{*subject.Item}
			if err := visit(nodes, "/item"); err != nil {
				return false, err
			}
			subject.Item = &nodes[0]
		}
		if subject.Response != nil {
			if err := visit(subject.Response.Content, "/response/content"); err != nil {
				return false, err
			}
		}
		return changed, nil
	}
	return false, fmt.Errorf("node rules require a semantic phase")
}

func protectConversionProvenance(before, after Value) error {
	// This checks changes in protected ownership; validity and scope have their
	// own boundaries. Identical bytes cannot introduce or rebind protected data.
	if before == after {
		return nil
	}
	allowed := map[string]int{}
	var collect func(Value, bool, *valueReader) error
	collect = func(v Value, checking bool, reader *valueReader) error {
		if v.IsObject() {
			fields, err := v.readObjectWithin(reader)
			if err != nil {
				return err
			}
			for _, key := range sortedKeys(fields) {
				child := fields[key]
				if key == "source" || key == "native" || key == "scope" || key == "resources" || key == "thoughtSignature" || key == "signature" || key == "encrypted_content" || key == "elysia_continuation" {
					id := key + ":" + hashValue(child)
					if key == "resources" {
						owner := Object{}
						for field, data := range fields {
							if field != "source" && field != "native" && field != "resources" && field != "children" {
								owner[field] = data
							}
						}
						identity, _ := EncodeValue(owner)
						id += ":" + hashValue(identity)
					}
					if checking && allowed[id] == 0 {
						return fmt.Errorf("conversion cannot create or alter protected %s", key)
					}
					if !checking {
						allowed[id]++
					} else {
						allowed[id]--
					}
					continue
				}
				if err := collect(child, checking, reader); err != nil {
					return err
				}
			}
		} else if strings.HasPrefix(strings.TrimSpace(v.raw), "[") {
			items, err := v.readArrayWithin(reader)
			if err != nil {
				return err
			}
			for _, item := range items {
				if err := collect(item, checking, reader); err != nil {
					return err
				}
			}
		}
		return nil
	}
	// Only fixed-size digests escape this synchronous traversal. Keep original
	// spelling for protection checks without cloning every enclosing payload.
	if err := collect(before, false, newNativeComparisonReader(before)); err != nil {
		return err
	}
	return collect(after, true, newNativeComparisonReader(after))
}

func conversionPolicyResourceError(conversion *CompiledConversion, phase ConversionPhase, direction Direction, rule ConversionRule, route ConversionContext, err error) error {
	err = resourceIssue(err, route.Source, direction, "conversion."+string(phase))
	var limit *ResourceLimitError
	var rejected *ConversionError
	if errors.As(err, &limit) && errors.As(err, &rejected) && conversion != nil {
		for index := range rejected.Issues {
			issue := &rejected.Issues[index]
			issue.RuleID, issue.PolicyHash = rule.ID, conversion.Hash
			issue.PolicyRevision, issue.Evidence = conversion.RuleRevisions[rule.ID], conversion.Origins[rule.ID]
		}
	}
	return err
}

func (c *CompiledConversion) TransformWire(ctx context.Context, input Value, route ConversionContext, sink *DiagnosticSink) (output Value, resultErr error) {
	if !c.HasPhase(ConversionWire) {
		return input, nil
	}
	direction := EncodeRequest
	if route.ResponseWire {
		direction = EncodeResponse
	}
	var activeRule ConversionRule
	defer func() {
		resultErr = conversionPolicyResourceError(c, ConversionWire, direction, activeRule, route, resultErr)
	}()
	if err := ctx.Err(); err != nil {
		return Value{}, err
	}
	limits := c.ruleLimits(ctx, ConversionWire, route)
	if err := checkResourceValue(input, limits, "semantic"); err != nil {
		return Value{}, err
	}
	value := input
	for _, rule := range c.phases[ConversionWire] {
		activeRule = rule
		if err := ctx.Err(); err != nil {
			return Value{}, err
		}
		if !rule.Match.matches(route, value) {
			if err := checkResourceValue(value, limits, "semantic"); err != nil {
				return Value{}, err
			}
			continue
		}
		before := value
		var err error
		var reason string
		switch rule.Action {
		case "warn", "reject":
			err = c.issue(rule, ConversionWire, route, rule.Path, rule.Reason, sink, false)
		case "set", "remove":
			op := SetValue
			if rule.Action == "remove" {
				pointer, _ := parsePointer(rule.Path)
				old, err := readValuePointer(value, pointer)
				if err != nil {
					return Value{}, err
				}
				if old.IsZero() {
					break
				}
				op = DeleteValue
			}
			value, err = ApplyMutations(value, []Mutation{{Op: op, Path: rule.Path, Value: rule.Value}}, limits)
			reason = "explicit field conversion: " + rule.Action
		case "transform":
			contextValue, _ := EncodeValue(route)
			state := evaluation{ctx: ctx, input: value, root: value, context: contextValue, budget: &evaluationBudget{limits: limits, stepLimit: c.limits.Nodes}}
			state.observeDocument(ctx, direction)
			value, err = c.expressionCode[rule.ID].evaluate(state)
			reason = "explicit expression conversion changed semantic or wire fields"
		default:
			return Value{}, ErrDirectPhaseEvaluationUnsupported
		}
		if err == nil && value != before {
			err = c.issue(rule, ConversionWire, route, rule.Path, reason, sink, true)
			if err == nil {
				err = protectConversionProvenance(before, value)
			}
		}
		if err != nil {
			return Value{}, err
		}
		if err := checkResourceValue(value, limits, "semantic"); err != nil {
			return Value{}, err
		}
	}
	return value, ctx.Err()
}

// --- conversion_options.go ---

type conversionOption struct {
	raw   Value
	value any
	err   error
}

// Compiled options are immutable. A copied/overridden rule only uses the cache
// when its exact value and expected type still agree; errors stay at execution.
func readConversionOption[T any](c *CompiledConversion, rule ConversionRule) (T, error) {
	if c != nil {
		if option, ok := c.options[rule.ID]; ok && option.raw == rule.Value {
			if value, ok := option.value.(T); ok {
				return value, option.err
			}
			if ptr, ok := option.value.(*T); ok && ptr != nil {
				return *ptr, option.err
			}
		}
	}
	var value T
	err := rule.Value.Decode(&value)
	return value, err
}

func readConversionOptionPtr[T any](c *CompiledConversion, rule ConversionRule) (*T, error) {
	if c != nil {
		if option, ok := c.options[rule.ID]; ok && option.raw == rule.Value {
			if ptr, ok := option.value.(*T); ok && ptr != nil {
				return ptr, option.err
			}
			if value, ok := option.value.(T); ok {
				return &value, option.err
			}
		}
	}
	value := new(T)
	err := rule.Value.Decode(value)
	return value, err
}

// --- conversion_policy.go ---

type ConversionPhase string

// ConversionPolicySchemaVersion identifies executable conversion policies.
const ConversionPolicySchemaVersion = 2

const (
	ConversionIngress     ConversionPhase = "ingress"
	ConversionRequest     ConversionPhase = "request"
	ConversionResponse    ConversionPhase = "response"
	ConversionEvent       ConversionPhase = "event"
	ConversionSourceEvent ConversionPhase = "source_event"
	ConversionWire        ConversionPhase = "wire"
)

// ConversionPolicy is separate from the immutable wire definition. Rules never
// grant model capabilities, credentials, provenance or executable code.
type ConversionPolicy struct {
	SchemaVersion int                      `json:"schemaVersion"`
	ID            string                   `json:"id"`
	Name          string                   `json:"name"`
	Mode          string                   `json:"mode,omitempty"`
	Limits        *Limits                  `json:"limits,omitempty"`
	Rules         []ConversionRule         `json:"rules"`
	Continuation  *ContinuationSettings    `json:"continuation,omitempty"`
	Usage         *ConversionUsageSettings `json:"usage,omitempty"`
}

type ContinuationSettings struct {
	ClientCarrier    bool  `json:"clientCarrier"`
	Persist          bool  `json:"persist"`
	RetentionSeconds int64 `json:"retentionSeconds"`
	TurnsPerSession  int   `json:"turnsPerSession"`
	MaxBytes         int64 `json:"maxBytes"`
	RecordBytes      int   `json:"recordBytes"`
}

type ConversionUsageSettings struct {
	DefaultIncludeUsage  bool `json:"defaultIncludeUsage"`
	CollectUpstreamUsage bool `json:"collectUpstreamUsage"`
}

type ConversionRule struct {
	// Compiled execution hint; never part of an authored policy or its hash.
	preparedOption *preparedConversionOption
	ID             string          `json:"id"`
	Order          int             `json:"order"`
	Enabled        bool            `json:"enabled"`
	Phase          ConversionPhase `json:"phase"`
	Match          ConversionMatch `json:"match"`
	Action         string          `json:"action"`
	Path           string          `json:"path,omitempty"`
	Value          Value           `json:"value,omitzero"`
	Expression     *Expression     `json:"expression,omitempty"`
	Reason         string          `json:"reason,omitempty"`
}

type ConversionMatch struct {
	SourceID     string    `json:"sourceId,omitempty"`
	TargetID     string    `json:"targetId,omitempty"`
	SourceFamily string    `json:"sourceFamily,omitempty"`
	TargetFamily string    `json:"targetFamily,omitempty"`
	SourceWire   string    `json:"sourceWire,omitempty"`
	TargetWire   string    `json:"targetWire,omitempty"`
	Model        string    `json:"model,omitempty"`
	Operation    string    `json:"operation,omitempty"`
	Transport    Transport `json:"transport,omitempty"`
	NodeKind     NodeKind  `json:"nodeKind,omitempty"`
	Path         string    `json:"path,omitempty"`
	Present      *bool     `json:"present,omitempty"`
}

type ConversionSelection struct {
	PolicyID     string            `json:"policyId,omitempty"`
	RevisionHash string            `json:"revisionHash,omitempty"`
	Overrides    *ConversionPolicy `json:"overrides,omitempty"`
}

type ConversionContext struct {
	ownedInput          bool
	continuation        *ContinuationBinding
	continuationEvent   *continuationEventObservation
	requireContinuation bool
	operation           *operationMetadata
	frameUsage          *frameUsageObservation
	selectedFrameUsage  *Usage
	fieldObservations   map[string]fieldObservation
	// ResponseWire is trusted delivery metadata, unavailable to mapping JSON.
	ResponseWire        bool                   `json:"-"`
	InterleavedThinking bool                   `json:"interleavedThinking,omitempty"`
	Delivery            *DeliveryState         `json:"-"`
	Scope               Scope                  `json:"-"`
	Source              Identity               `json:"source"`
	Target              Identity               `json:"target"`
	Model               string                 `json:"model"`
	Operation           string                 `json:"operation"`
	Transport           Transport              `json:"transport"`
	Reasoning           *ReasoningCapabilities `json:"reasoning,omitempty"`
}

// WithOwnedInput declares that the caller exclusively owns the decoded semantic
// input and will not reuse it concurrently or after conversion returns.
func (route ConversionContext) WithOwnedInput() ConversionContext {
	route.ownedInput = true
	return route
}

type CompiledConversion struct {
	sourcePreludes        []ConversionRule
	preludes              []ConversionRule
	streamDispositions    map[string]ConversionRule
	recovery              map[ConversionPhase][]ConversionRule
	needsFrameUsage       bool
	hasBufferNodeRule     bool
	sameProtoNativeReq    bool
	sameProtoNativeResp   bool
	cleanDeltaEventNoop   bool
	sameProtoTarget       Identity
	eventTarget           Identity
	sameProtoModelPolicy  *compiledModelPolicy
	phases                map[ConversionPhase][]ConversionRule
	options               map[string]conversionOption
	VerifiedProviderRules map[string]bool    `json:"-"`
	VerificationContext   *ConversionContext `json:"-"`
	Policy                ConversionPolicy   `json:"policy"`
	Hash                  string             `json:"hash"`
	Origins               map[string]string  `json:"origins"`
	RuleRevisions         map[string]string  `json:"ruleRevisions"`
	expressionCode        map[string]runtimeExpression
	limits                Limits
}

// SameProtocolFastPaths reports which phases leave a clean native-decoded
// document of the same protocol unchanged without running its rules.
func (c *CompiledConversion) SameProtocolFastPaths() (request, response, event bool) {
	return c.sameProtoNativeReq, c.sameProtoNativeResp, c.cleanDeltaEventNoop
}

// ForExecution shares immutable compiled policy data but gives each execution
// its own provider-evidence and verification slots. Policy metadata must not be
// mutated after compilation.
func (c *CompiledConversion) ForExecution() *CompiledConversion {
	copy := *c
	copy.VerifiedProviderRules = nil
	copy.VerificationContext = nil
	return &copy
}

// ResolveConversion applies complete rule replacement by stable ID; no implicit
// concatenation or duplicate execution. Equal order in a phase is ambiguous.
// Without the compiled packages the same-protocol native fast paths stay off.
func ResolveConversion(layers ...ConversionPolicy) (*CompiledConversion, error) {
	return resolveConversion(nil, nil, layers)
}

// ResolveConversionForPair also binds the compiled packages the conversion
// serves. The same-protocol native fast paths skip a package's default rules,
// which only a codec generated for that package can vouch for.
func ResolveConversionForPair(ingress, upstream *Compiled, layers ...ConversionPolicy) (*CompiledConversion, error) {
	return resolveConversion(ingress, upstream, layers)
}

func resolveConversion(ingress, upstream *Compiled, layers []ConversionPolicy) (*CompiledConversion, error) {
	effective := ConversionPolicy{SchemaVersion: ConversionPolicySchemaVersion, ID: "resolved", Name: "Resolved", Mode: "compatible", Rules: []ConversionRule{}}
	rules := map[string]ConversionRule{}
	origins := map[string]string{}
	revisions := map[string]string{}
	for _, layer := range layers {
		if layer.SchemaVersion != ConversionPolicySchemaVersion {
			return nil, fmt.Errorf("conversion schemaVersion must be %d", ConversionPolicySchemaVersion)
		}
		if layer.Mode != "" {
			effective.Mode = layer.Mode
		}
		if layer.Limits != nil {
			l := *layer.Limits
			effective.Limits = &l
		}
		if layer.Continuation != nil {
			v := *layer.Continuation
			effective.Continuation = &v
		}
		if layer.Usage != nil {
			v := *layer.Usage
			effective.Usage = &v
		}
		layerValue, _ := EncodeValue(layer)
		seen := map[string]bool{}
		for _, rule := range layer.Rules {
			if seen[rule.ID] {
				return nil, fmt.Errorf("duplicate conversion rule %q", rule.ID)
			}
			seen[rule.ID] = true
			rules[rule.ID] = rule
			origins[rule.ID] = layer.ID
			revisions[rule.ID] = hashValue(layerValue)
		}
	}
	for _, rule := range rules {
		effective.Rules = append(effective.Rules, rule)
	}
	sort.Slice(effective.Rules, func(i, j int) bool {
		if effective.Rules[i].Order == effective.Rules[j].Order {
			return effective.Rules[i].ID < effective.Rules[j].ID
		}
		return effective.Rules[i].Order < effective.Rules[j].Order
	})
	c, err := compileConversion(effective, ingress, upstream)
	if err != nil {
		return nil, err
	}
	c.Origins = origins
	c.RuleRevisions = revisions
	c.analyzeSameProtocolNativeFastPath(ingress, upstream)
	return c, nil
}

func CompileConversion(p ConversionPolicy) (*CompiledConversion, error) {
	return compileConversion(p, nil, nil)
}

func compileConversion(p ConversionPolicy, ingress, upstream *Compiled) (*CompiledConversion, error) {
	if p.SchemaVersion != ConversionPolicySchemaVersion || !definitionIdentifier.MatchString(p.ID) {
		return nil, fmt.Errorf("invalid conversion policy schema or id")
	}
	if p.Mode == "" {
		p.Mode = "compatible"
	}
	if p.Mode != "compatible" && p.Mode != "strict" {
		return nil, fmt.Errorf("conversion mode must be compatible or strict")
	}
	limits := DefaultLimits()
	if p.Limits != nil {
		limits = *p.Limits
	}
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	cap := DefaultLimits()
	if limits.Depth > cap.Depth || limits.Nodes > cap.Nodes || limits.Mutations > cap.Mutations || limits.StateItems > cap.StateItems || limits.BufferBytes > cap.BufferBytes {
		return nil, fmt.Errorf("conversion limits cannot exceed engine limits")
	}
	if len(p.Rules) > limits.Mutations {
		return nil, fmt.Errorf("conversion rule limit exceeded")
	}
	if s := p.Continuation; s != nil && (s.RetentionSeconds <= 0 || s.RetentionSeconds > 365*24*3600 || s.TurnsPerSession <= 0 || s.MaxBytes <= 0 || s.RecordBytes <= 0 || s.RecordBytes > limits.BufferBytes) {
		return nil, fmt.Errorf("invalid continuation retention or limits")
	}
	c := &CompiledConversion{options: map[string]conversionOption{}, Policy: p, limits: limits, Origins: map[string]string{}}
	compiler := &expressionCompiler{limits: limits, references: map[string]Expression{}, resolving: map[string]bool{}, used: map[string]bool{}}
	actions := map[string]conversionAction{}
	for _, action := range conversionActionCatalog() {
		actions[action.name] = action
	}
	seen, orders := map[string]bool{}, map[string]string{}
	for _, r := range p.Rules {
		if !definitionIdentifier.MatchString(r.ID) || seen[r.ID] {
			return nil, fmt.Errorf("invalid or duplicate rule id %q", r.ID)
		}
		seen[r.ID] = true
		if !slices.Contains(conversionPhases(), r.Phase) {
			return nil, fmt.Errorf("unknown conversion phase %q", r.Phase)
		}
		key := fmt.Sprintf("%s:%d", r.Phase, r.Order)
		if r.Enabled && orders[key] != "" {
			return nil, fmt.Errorf("ambiguous conversion rule order %s: %q and %q", key, orders[key], r.ID)
		}
		if r.Enabled {
			orders[key] = r.ID
		}
		action, exists := actions[r.Action]
		if !exists {
			return nil, fmt.Errorf("unknown conversion action %q", r.Action)
		}
		if err := action.validate(r); err != nil {
			return nil, err
		}
		if r.Action == "source_prelude" {
			option, err := compileSourcePreludeOption(r, limits)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if r.Action == "event_prelude" {
			option, err := compileEventPreludeOption(r, limits)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if r.Action == "stream_disposition" {
			option, err := compileStreamDispositionOption(r)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if r.Action == "control_event" {
			option, err := compileControlEventOption(r)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if r.Action == "continuation_recovery" {
			option, err := compileContinuationRecovery(r, limits)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if r.Action == "auxiliary_event" {
			option, err := compileAuxiliaryOption(r)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if r.Action == "core_controls" {
			option, err := compileCoreControlOption(r, limits)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if r.Action == "model_controls" {
			option, err := compileModelControlOptions(r.Value, limits)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if r.Action == "request_projection" {
			option, err := compileRequestProjectionOption(r.Value, limits)
			if err != nil {
				return nil, err
			}
			c.options[r.ID] = option
		} else if action.parseOption != nil {
			c.options[r.ID] = action.parseOption(r.Value)

		}
		if r.Match.NodeKind != "" {
			if r.Phase == ConversionWire {
				return nil, fmt.Errorf("node conditions require a semantic phase")
			}
			if !slices.Contains([]NodeKind{MessageNode, TextNode, ImageNode, AudioNode, VideoNode, DocumentNode, ReasoningNode, RefusalNode, ToolCallNode, ToolResultNode, ServerToolNode, OpaqueNode}, r.Match.NodeKind) {
				return nil, fmt.Errorf("unknown conversion node kind %q", r.Match.NodeKind)
			}
		}
		if r.Match.Transport != "" && !slices.Contains(TransportCatalog(), r.Match.Transport) {
			return nil, fmt.Errorf("unknown conversion transport %q", r.Match.Transport)
		}
		for _, ptr := range []string{r.Path, r.Match.Path} {
			if _, err := parsePointer(ptr); err != nil {
				return nil, err
			}
		}
		if r.Match.Model != "" {
			if _, err := path.Match(r.Match.Model, ""); err != nil {
				return nil, err
			}
		}
		if r.Action == "set" && r.Value.IsZero() {
			return nil, fmt.Errorf("set rule %s requires value", r.ID)
		}
		if r.Action == "transform" {
			if r.Expression == nil {
				return nil, fmt.Errorf("transform rule %s requires expression", r.ID)
			}
			e, err := compiler.compilePlan(*r.Expression, "/rules/"+r.ID+"/expression", expressionScope{}, 1)
			if err != nil {
				return nil, err
			}
			code, err := compiler.compileRuntimeExpression(e)
			if err != nil {
				return nil, err
			}
			if c.expressionCode == nil {
				c.expressionCode = make(map[string]runtimeExpression)
			}
			c.expressionCode[r.ID] = code
		}
	}
	sort.SliceStable(c.Policy.Rules, func(i, j int) bool { return c.Policy.Rules[i].Order < c.Policy.Rules[j].Order })
	value, err := EncodeValue(c.Policy)
	if err != nil {
		return nil, err
	}
	c.Hash = hashValue(value)
	c.phases = make(map[ConversionPhase][]ConversionRule)
	for _, rule := range c.Policy.Rules {
		if !rule.Enabled {
			continue
		}
		if rule.Action == "source_prelude" {
			c.sourcePreludes = append(c.sourcePreludes, rule)
			continue
		}
		if rule.Action == "event_prelude" {
			c.preludes = append(c.preludes, rule)
			continue
		}
		if rule.Action == "stream_disposition" {
			if c.streamDispositions == nil {
				c.streamDispositions = make(map[string]ConversionRule)
			}
			c.streamDispositions[rule.ID] = rule
			continue
		}
		c.phases[rule.Phase] = append(c.phases[rule.Phase], rule)
		if rule.Action == "continuation_recovery" {
			if c.recovery == nil {
				c.recovery = map[ConversionPhase][]ConversionRule{}
			}
			c.recovery[rule.Phase] = append(c.recovery[rule.Phase], rule)
		}
		if rule.Action == "core_controls" && rule.Phase == ConversionEvent {
			option, _ := readConversionOptionPtr[coreControlOptions](c, rule)
			c.needsFrameUsage = c.needsFrameUsage || (option != nil && option.FrameUsage)
		}
		if rule.Action == "buffer_node" && rule.Phase == ConversionEvent {
			c.hasBufferNodeRule = true
		}
	}
	compiler.releaseGraph()
	return c, nil
}

const defaultConversionPolicyID = "engine-default"

func buildDefaultRuleValueMap(ingress, upstream *Compiled) map[string]Value {
	def := DefaultConversionPolicy(ingress, upstream)
	out := make(map[string]Value, len(def.Rules))
	for _, rule := range def.Rules {
		if encoded, err := EncodeValue(rule); err == nil {
			out[rule.ID] = encoded
		}
	}
	return out
}

func isBuiltinDefaultRule(rule ConversionRule, origin string, defaultRules map[string]Value) bool {
	if origin != defaultConversionPolicyID {
		return false
	}
	expected, exists := defaultRules[rule.ID]
	if !exists {
		return false
	}
	actual, err := EncodeValue(rule)
	return err == nil && actual.raw == expected.raw
}

// analyzeSameProtocolNativeFastPath marks the phases whose rules are known to
// leave a clean native-decoded document of the same protocol unchanged. The
// packages' codecs vouch for their own default rules; custom operator rules or
// overridden defaults always run through the full conversion engine.
func (c *CompiledConversion) analyzeSameProtocolNativeFastPath(ingress, upstream *Compiled) {
	if c.Policy.Mode != "compatible" || !ingress.NativePassthrough() || !upstream.NativePassthrough() {
		return
	}
	defaultRules := buildDefaultRuleValueMap(ingress, upstream)
	isCleanMatch := func(m ConversionMatch) bool {
		return m.SourceID == "" && m.TargetID == "" && m.SourceFamily == "" && m.TargetFamily == "" &&
			m.SourceWire == "" && m.TargetWire == "" && m.Model == "" &&
			m.Operation == "" && m.Transport == "" && m.NodeKind == "" &&
			m.Path == "" && m.Present == nil
	}
	var target Identity
	setTarget := func(id Identity) bool {
		if target.DefinitionID == "" {
			target = id
			return true
		}
		return target == id
	}
	// Analyze ConversionIngress + ConversionRequest
	if len(c.phases[ConversionIngress]) == 0 && len(c.phases[ConversionRequest]) > 0 {
		okReq := true
		var modelPol *compiledModelPolicy
		for _, rule := range c.phases[ConversionRequest] {
			if !isCleanMatch(rule.Match) || !isBuiltinDefaultRule(rule, c.Origins[rule.ID], defaultRules) {
				okReq = false
				break
			}
			switch rule.Action {
			case "core_controls":
				opt, err := readConversionOptionPtr[coreControlOptions](c, rule)
				if err != nil || opt == nil || opt.CoreVersion != ProtocolCoreVersion || !setTarget(opt.Target) {
					okReq = false
				}
			case "model_controls":
				opt, err := readConversionOption[modelControlOptions](c, rule)
				if err != nil || opt.CoreVersion != ProtocolCoreVersion || !setTarget(opt.Target) || opt.plan == nil || modelPol != nil {
					okReq = false
				} else {
					modelPol = opt.plan
				}
			case "request_projection":
				opt, err := readConversionOption[requestProjectionOptions](c, rule)
				if err != nil || opt.corePlan == nil || opt.corePlan.coreVersion != ProtocolCoreVersion || !setTarget(opt.corePlan.target) {
					okReq = false
				}
			case "continuation_recovery":
				// No-op when no node carries resources.
			default:
				okReq = false
			}
			if !okReq {
				break
			}
		}
		if okReq && target.DefinitionID != "" {
			c.sameProtoNativeReq = true
			c.sameProtoTarget = target
			c.sameProtoModelPolicy = modelPol
		}
	}
	// Analyze ConversionResponse
	isCleanRespMatch := func(m ConversionMatch) bool {
		return m.SourceID == "" && m.TargetID == "" && m.SourceFamily == "" && m.TargetFamily == "" &&
			m.SourceWire == "" && m.TargetWire == "" && m.Model == "" &&
			m.Operation == "" && (m.Transport == "" || m.Transport == HTTPJSON) &&
			m.NodeKind == "" && m.Path == "" && m.Present == nil
	}
	if len(c.phases[ConversionResponse]) > 0 {
		okResp := true
		var respTarget Identity
		setRespTarget := func(id Identity) bool {
			if respTarget.DefinitionID == "" {
				respTarget = id
				return true
			}
			return respTarget == id
		}
		for _, rule := range c.phases[ConversionResponse] {
			if !isCleanRespMatch(rule.Match) || !isBuiltinDefaultRule(rule, c.Origins[rule.ID], defaultRules) {
				okResp = false
				break
			}
			switch rule.Action {
			case "core_controls":
				opt, err := readConversionOptionPtr[coreControlOptions](c, rule)
				if err != nil || opt == nil || opt.CoreVersion != ProtocolCoreVersion || !setRespTarget(opt.Target) {
					okResp = false
				}
			case "continuation_recovery":
			default:
				okResp = false
			}
			if !okResp {
				break
			}
		}
		if okResp && respTarget.DefinitionID != "" && (c.sameProtoTarget.DefinitionID == "" || c.sameProtoTarget == respTarget) {
			c.sameProtoNativeResp = true
			c.sameProtoTarget = respTarget
		}
	}
	// Analyze ConversionEvent for plain ItemDelta fast-path (works cross-protocol too!)
	if len(c.phases[ConversionEvent]) > 0 {
		okEv := true
		var evTarget Identity
		setEvTarget := func(id Identity) bool {
			if evTarget.DefinitionID == "" {
				evTarget = id
				return true
			}
			return evTarget == id
		}
		for _, rule := range c.phases[ConversionEvent] {
			if !isCleanMatch(rule.Match) || !isBuiltinDefaultRule(rule, c.Origins[rule.ID], defaultRules) {
				okEv = false
				break
			}
			switch rule.Action {
			case "core_controls":
				opt, err := readConversionOptionPtr[coreControlOptions](c, rule)
				if err != nil || opt == nil || opt.CoreVersion != ProtocolCoreVersion || !setEvTarget(opt.Target) {
					okEv = false
				}
			case "control_event", "auxiliary_event", "continuation_recovery", "buffer_node":
				// No-op on plain text ItemDelta (no control/auxiliary/resources/buffered node).
			default:
				okEv = false
			}
			if !okEv {
				break
			}
		}
		if okEv && evTarget.DefinitionID != "" {
			c.cleanDeltaEventNoop = true
			c.eventTarget = evTarget
		}
	}
}

func (m ConversionMatch) matches(ctx ConversionContext, input Value) bool {
	if !m.matchesRoute(ctx) {
		return false
	}
	if m.Present != nil {
		ptr, _ := parsePointer(m.Path)
		v, err := readValuePointer(input, ptr)
		if err != nil || (!v.IsZero()) != *m.Present {
			return false
		}
	}
	return true
}

func (m ConversionMatch) matchesRoute(ctx ConversionContext) bool {
	for _, pair := range [][2]string{{m.SourceID, ctx.Source.DefinitionID}, {m.TargetID, ctx.Target.DefinitionID}, {m.SourceFamily, ctx.Source.Family}, {m.TargetFamily, ctx.Target.Family}, {m.SourceWire, ctx.Source.WireVersion}, {m.TargetWire, ctx.Target.WireVersion}, {m.Operation, ctx.Operation}, {string(m.Transport), string(ctx.Transport)}} {
		if pair[0] != "" && pair[0] != pair[1] {
			return false
		}
	}
	if m.Model != "" {
		ok, _ := path.Match(m.Model, ctx.Model)
		if !ok {
			return false
		}
	}
	return true
}

func (m ConversionMatch) matchesSemantic(ctx ConversionContext, document any) bool {
	if !m.matchesRoute(ctx) {
		return false
	}
	if m.Present == nil {
		return true
	}
	if m.Path == "" {
		return *m.Present
	}
	pointer, _ := parsePointer(m.Path)
	var selected JSONOutput
	var err error
	switch value := document.(type) {
	case *Request:
		selected, err = readCoreRequestOutput(value, pointer, nil)
	case *Response:
		selected, err = readCoreResponseOutput(value, pointer, nil)
	case *Event:
		selected, err = readCoreEventOutput(value, pointer, nil)
	case *Node:
		selected, err = readCoreNode(*value, pointer, nil)
	default:
		panic("presence requires a semantic document")
	}
	// Traversal errors mean no match, including for Present=false, just as in
	// the wire matcher. Explicit null remains a present value.
	return err == nil && !selected.IsZero() == *m.Present
}

func (m ConversionMatch) MatchesContext(ctx ConversionContext) bool { return m.matches(ctx, Value{}) }

func (c *CompiledConversion) issue(rule ConversionRule, phase ConversionPhase, ctx ConversionContext, at, reason string, sink *DiagnosticSink, lossy bool) error {
	return c.issueSeverity(rule, phase, ctx, at, reason, sink, lossy, SeverityWarning)
}

func (c *CompiledConversion) issueSeverity(rule ConversionRule, phase ConversionPhase, ctx ConversionContext, at, reason string, sink *DiagnosticSink, lossy bool, severity Severity) error {
	if rule.Action == "reject" || (lossy && c.Policy.Mode == "strict") {
		severity = SeverityError
	}
	fidelity := "preserved"
	if lossy {
		fidelity = "lossy_compatible"
	}
	issue := ConversionIssue{Fidelity: fidelity, Code: ConversionDegraded, Severity: severity, Protocol: ctx.Target, Stage: "conversion." + string(phase), Path: at, Reason: reason, RuleID: rule.ID, PolicyHash: c.Hash, PolicyRevision: c.RuleRevisions[rule.ID], Evidence: c.Origins[rule.ID]}
	if phase == ConversionRequest {
		issue.Direction = EncodeRequest
	}
	if severity == SeverityError {
		issue.Code = ConversionRejected
		issue.Fidelity = "rejected"
		failure := IssuesError([]ConversionIssue{issue})
		if rule.Action != "reject" && phase == ConversionRequest {
			return candidateFailure(failure)
		}
		return failure
	}
	sink.Add(issue)
	return nil
}

// ConversionHash returns the resolved policy hash, or empty for no policy.
func ConversionHash(c *CompiledConversion) string {
	if c == nil {
		return ""
	}
	return c.Hash
}

func (c *CompiledConversion) HasPhase(phase ConversionPhase) bool {
	if c == nil {
		return false
	}
	return len(c.phases[phase]) != 0
}

func (c *CompiledConversion) Wire(ctx context.Context, body []byte, route ConversionContext, sink *DiagnosticSink) ([]byte, error) {
	if !c.HasPhase(ConversionWire) {
		return body, nil
	}
	value, err := ParseValue(body)
	if err != nil {
		return nil, err
	}
	output, err := c.TransformWire(ctx, value, route, sink)
	if err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func (c *CompiledConversion) WithVerificationContext(route ConversionContext) *CompiledConversion {
	route.frameUsage = nil
	// Observed response fields belong to a single attempt, never a binding proof.
	route.fieldObservations = nil
	if route.Reasoning != nil {
		capability := *route.Reasoning
		capability.Levels = slices.Clone(capability.Levels)
		capability.DisabledLevels = slices.Clone(capability.DisabledLevels)
		capability.BetweenToolsLevels = slices.Clone(capability.BetweenToolsLevels)
		route.Reasoning = &capability
	}
	copy := *c
	copy.VerificationContext = &route
	return &copy
}
func (c *CompiledConversion) ContextHash() string {
	if c == nil || c.VerificationContext == nil {
		return ""
	}
	value, _ := EncodeValue(c.VerificationContext)
	return hashValue(value)
}

// VerificationRoute binds model constraints to the fixture's wire direction.
// A stream binding's saved transport cannot turn its JSON adapter check into SSE.
func (c *CompiledConversion) VerificationRoute(source, target Identity, transport Transport) ConversionContext {
	created, _ := EncodeValue(1)
	route := ConversionContext{Source: source, Target: target, Transport: transport, Delivery: &DeliveryState{ID: StringValue("response_verification"), Created: created}}
	if c != nil && c.VerificationContext != nil {
		route.Reasoning = c.VerificationContext.Reasoning
		route.InterleavedThinking = c.VerificationContext.InterleavedThinking
		route.Model = c.VerificationContext.Model
		route.Operation = c.VerificationContext.Operation
	}
	return route
}
func (c *CompiledConversion) ContextDependent() bool {
	for _, r := range c.Policy.Rules {
		if r.Enabled && (r.Action == "model_controls" || r.Action == "provider_signature" || r.Match.Model != "" || r.Match.Operation != "" || r.Match.Transport != "") {
			return true
		}
	}
	return false
}

// Compatibility values are explicit configuration, never engine defaults.
func ProviderSignatureValue(value Value) (Value, error) {
	var plain string
	if value.Decode(&plain) == nil && plain != "" {
		return StringValue(plain), nil
	}
	var input struct {
		Value    string `json:"value"`
		Encoding string `json:"encoding"`
	}
	if err := decodeContract(value.Bytes(), &input); err != nil || input.Value == "" {
		return Value{}, fmt.Errorf("provider_signature requires a nonempty value and raw/base64 encoding")
	}
	switch input.Encoding {
	case "raw":
		return StringValue(input.Value), nil
	case "base64":
		return StringValue(base64.StdEncoding.EncodeToString([]byte(input.Value))), nil
	}
	return Value{}, fmt.Errorf("provider_signature encoding must be raw or base64")
}

// --- conversion_projection.go ---

func (s *Service) ResolvePreviewConversion(route ConversionContext, phase ConversionPhase, policy *ConversionPolicy) (*CompiledConversion, ConversionContext, error) {
	return s.View().resolvePreviewConversion(route, phase, policy)
}

func (view RegistryView) resolvePreviewConversion(route ConversionContext, phase ConversionPhase, policy *ConversionPolicy) (*CompiledConversion, ConversionContext, error) {
	source, sourceOK := view.Pin(route.Source.DefinitionID)
	target, targetOK := view.Pin(route.Target.DefinitionID)
	if !sourceOK || !targetOK {
		return nil, route, streamIssue(InvalidInput, "/context", "preview requires active source and target protocol IDs")
	}
	route.Source, route.Target = source.Identity(), target.Identity()
	created, _ := EncodeValue(1)
	route.Delivery = &DeliveryState{ID: StringValue("response_preview"), Created: created}
	ingress, upstream := source, target
	if phase == ConversionResponse || phase == ConversionEvent || phase == ConversionSourceEvent || phase == ConversionWire && route.ResponseWire {
		ingress, upstream = target, source
	}
	layers := []ConversionPolicy{DefaultConversionPolicy(ingress, upstream)}
	if policy != nil {
		layers = append(layers, *policy)
	}
	c, err := ResolveConversionForPair(ingress, upstream, layers...)
	return c, route, err
}

// DefaultConversionPolicy combines source input rules and target output rules.
// Usage collection is gateway intent; each target mapping chooses its wire form.
func DefaultConversionPolicy(ingress, upstream *Compiled) ConversionPolicy {
	p := ConversionPolicy{SchemaVersion: ConversionPolicySchemaVersion, ID: "engine-default", Name: "引擎默认", Mode: "compatible", Rules: []ConversionRule{},
		Continuation: &ContinuationSettings{ClientCarrier: true, Persist: true, RetentionSeconds: 7 * 24 * 3600, TurnsPerSession: 64, MaxBytes: 512 << 20, RecordBytes: 8 << 20}}
	p.Rules = append(p.Rules, upstream.defaultRequestConversionRules(ingress)...)
	p.Rules = append(p.Rules, upstream.defaultConversionRules(ConversionSourceEvent)...)
	p.Rules = append(p.Rules, ingress.defaultConversionRules(ConversionResponse)...)
	p.Rules = append(p.Rules, ingress.defaultConversionRules(ConversionEvent)...)
	if upstream != nil {
		p.Usage = &ConversionUsageSettings{CollectUpstreamUsage: true}
	}
	return p
}

// ValidateUsageArithmetic runs before projection, so a removed subtotal cannot
// hide an invalid upstream result or an invalid authored semantic mapping.
func ValidateUsageArithmetic(usage *Usage) error {
	if usage == nil {
		return nil
	}
	return validateUsageArithmeticRegions(usage, JSONLeaf(usage.ExecutionSpeed), JSONLeaf(usage.Executions), JSONLeaf(usage.Attribution), JSONLeaf(usage.CacheBilling))
}

func validateUsageArithmeticRegions(usage *Usage, speed, executions, attribution, billing JSONOutput) error {
	if err := validateExecutionUsage(usage, speed, executions); err != nil {
		return err
	}
	if err := validateModalityUsage(usage); err != nil {
		return err
	}
	if err := validateCacheWriteRetention(usage); err != nil {
		return err
	}
	if !attribution.IsZero() {
		known, err := parseUsageAttribution(attribution)
		if err != nil {
			return err
		}
		if !known {
			return streamIssue(UnsupportedCapability, "/usage/attribution", "unknown attribution shape requires explicit mapping")
		}
	}
	if !billing.IsZero() {
		known, err := parseCacheBilling(billing)
		if err != nil {
			return err
		}
		if !known {
			return streamIssue(UnsupportedCapability, "/usage/cacheBilling", "unknown billing disclosure requires explicit mapping")
		}
	}
	if count, ok := usage.Details["uncached_input_tokens"]; ok {
		if usage.Input == nil {
			return streamIssue(InvalidInput, "/usage/details/uncached_input_tokens", "uncached subtotal requires total input")
		}
		expected := usage.Input.Count
		for _, cached := range []*Counter{usage.CacheRead, usage.CacheCreation} {
			if cached != nil {
				expected -= cached.Count
			}
		}
		if expected != count.Count {
			return streamIssue(InvalidInput, "/usage/details/uncached_input_tokens", "uncached subtotal disagrees with normalized input")
		}
	}
	if reasoning, ok := usage.Details["output.reasoning_tokens"]; ok && usage.Output != nil && reasoning.Count > usage.Output.Count {
		return streamIssue(InvalidInput, "/usage/details/output.reasoning_tokens", "reasoning output exceeds total output")
	}
	return validateToolUsageArithmetic(usage)
}

// --- conversion_request_fields.go ---

const requestFieldScope = "request_field"

func validateRequestFieldDisposition(direction Direction, effect ProtocolSemanticEffect) error {
	if direction != EncodeRequest || (effect.Kind != "default" && effect.Kind != "reject" && effect.Kind != "drop") || effect.Target != "" || effect.Layout != nil || effect.ValueMapping != nil || effect.When == nil || strings.TrimSpace(effect.Reason) == "" {
		return fmt.Errorf("request_field requires an explicit default, drop or reject disposition")
	}
	if (effect.Kind == "default") == effect.Default.IsZero() {
		return fmt.Errorf("only default requires a declared value")
	}
	if effect.Kind == "drop" {
		if effect.Severity != SeverityInfo && effect.Severity != SeverityWarning {
			return fmt.Errorf("field drop requires severity info or warning")
		}
	} else if effect.Severity != "" {
		return fmt.Errorf("only field drop supports an authored severity")
	}
	_, err := compileRequestFieldClear(effect.Path)
	return err
}

func (c *CompiledConversion) projectRequestIntentsTracked(ctx context.Context, request *Request, route ConversionContext, rule ConversionRule, plan *compiledRequestProjection, sink *DiagnosticSink) (bool, error) {
	if plan == nil {
		return false, fmt.Errorf("core projection requires a compiled rule")
	}
	if route.Target != plan.target || request.SchemaVersion != plan.coreVersion {
		return false, streamIssue(InvalidInput, "/", "projection does not match the pinned target and core version")
	}
	hasCache := hasRequestCacheIntents(request)
	hasField := hasRequestFieldIntents(request, plan.effects)
	if !hasCache && !hasField {
		return false, nil
	}
	budget := &evaluationBudget{limits: c.phaseLimits(ctx, ConversionRequest), stepLimit: c.limits.Nodes}
	changed := false
	for _, group := range plan.groups {
		part := *plan
		part.effects = plan.effects[group.start:group.end]
		if group.scope == cacheIntentScope {
			if !hasCache {
				continue
			}
			if err := c.projectCacheIntentGroup(ctx, request, nil, route, rule, &part, sink, budget); err != nil {
				return true, err
			}
			changed = true
		} else {
			if !hasField {
				continue
			}
			groupChanged, err := c.projectRequestFields(ctx, request, route, rule, &part, sink, budget)
			if err != nil {
				return true, err
			}
			changed = changed || groupChanged
		}
	}
	return changed, nil
}

func requestFieldDispositionMatches(ctx context.Context, request *Request, effect compiledSemanticEffect, budget *evaluationBudget) (bool, error) {
	output, err := readCoreRequest(*request, effect.corePointer, nil)
	if err != nil {
		return false, err
	}
	if output.IsZero() {
		return false, nil
	}
	value := output.value
	condition, err := effect.whenCode.evaluate(evaluation{ctx: ctx, input: value, root: value, budget: budget})
	if err != nil {
		return false, err
	}
	isMatch, err := readBoolean(condition)
	if err != nil || !isMatch {
		return false, err
	}
	if effect.kind == "default" && !equalValues(value, effect.defaultValue) {
		return false, streamIssue(UnsupportedCapability, effect.path, "field differs from the declared equivalent default")
	}
	return true, nil
}

func (c *CompiledConversion) projectRequestFields(ctx context.Context, request *Request, route ConversionContext, rule ConversionRule, plan *compiledRequestProjection, sink *DiagnosticSink, budget *evaluationBudget) (bool, error) {
	changed := false
	for _, effect := range plan.effects {
		isMatch, err := requestFieldDispositionMatches(ctx, request, effect, budget)
		if err != nil {
			return changed, err
		}
		if !isMatch {
			continue
		}
		if effect.kind == "reject" {
			rejected := rule
			rejected.Action = "reject"
			return changed, c.issue(rejected, ConversionRequest, route, effect.path, effect.reason, sink, false)
		}
		if plan.native && request.Native != nil && CanPreserveNative(request.Native.Source, Target{Protocol: plan.target, Direction: EncodeRequest}) {
			return changed, c.requestProjectionError(rule, route, effect.path, UnsupportedNative, "field default has no proven deletion contract for same-wire native replay")
		}
		if effect.kind == "drop" {
			if err := c.issueSeverity(rule, ConversionRequest, route, effect.path, effect.reason, sink, true, effect.severity); err != nil {
				return changed, err
			}
		} else {
			c.normalized(rule, route, effect.path, effect.reason, sink)
		}
		effect.clearField(request)
		changed = true
	}
	return changed, nil
}

func (compiled *Compiled) checkRequestFieldDispositions(state evaluation, limits Limits, options EvaluationContext) error {
	request := state.coreRequest
	if request == nil {
		var err error
		request, err = decodeCoreRequestOutput(JSONLeaf(state.input))
		if err != nil {
			return err
		}
	}
	if compiled.native.Preserve && request.Native != nil && CanPreserveNative(request.Native.Source, compiled.target(EncodeRequest, options)) {
		replay := options.requestReplay
		if replay == nil {
			replay = newRequestReplay(compiled, options)
		}
		prepared, err := replay.load(state.ctx, request.Native)
		if err != nil {
			return err
		}
		if err := compiled.checkRequestFieldDispositionMatches(state.ctx, prepared.baseline, limits, true); err != nil {
			return err
		}
	}
	return compiled.checkRequestFieldDispositionMatches(state.ctx, request, limits, false)
}

func (compiled *Compiled) checkRequestFieldDispositionMatches(ctx context.Context, request *Request, limits Limits, native bool) error {
	if !hasRequestFieldIntents(request, compiled.packagePlan.effects[EncodeRequest]) {
		return nil
	}
	budget := &evaluationBudget{limits: limits, stepLimit: limits.Nodes}
	for _, effect := range compiled.packagePlan.effects[EncodeRequest] {
		if effect.scope != requestFieldScope {
			continue
		}
		isMatch, err := requestFieldDispositionMatches(ctx, request, effect, budget)
		if err != nil {
			return err
		}
		if isMatch {
			if native {
				return streamIssue(UnsupportedNative, "/native", "original field intent has no proven deletion contract for native replay")
			}
			return streamIssue(UnsupportedCapability, effect.path, "field intent requires the selected request-projection policy before encoding")
		}
	}
	return nil
}

func hasRequestFieldIntents(request *Request, effects []compiledSemanticEffect) bool {
	for _, effect := range effects {
		if effect.scope == requestFieldScope {
			value, _ := readCoreRequest(*request, effect.corePointer, nil)
			if !value.IsZero() {
				return true
			}
		}
	}
	return false
}

// --- conversion_request_plan.go ---

type compiledRequestProjection struct {
	coreVersion int
	target      Identity
	native      bool
	effects     []compiledSemanticEffect
	groups      []requestProjectionGroup
}

type requestProjectionGroup struct {
	scope      string
	start, end int
}

func requestProjectionSchema() map[string]any {
	return map[string]any{"type": "object", "required": []string{"core"}, "properties": map[string]any{
		"core": map[string]any{"type": "object", "required": []string{"coreVersion", "target", "mappingHash", "effects"}},
	}}
}

func compileRequestProjectionOption(raw Value, limits Limits) (conversionOption, error) {
	var options requestProjectionOptions
	if err := decodeContract(raw.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	if options.Core == nil {
		return conversionOption{}, fmt.Errorf("request_projection requires core")
	}
	{
		spec := options.Core
		if spec.CoreVersion != ProtocolCoreVersion || spec.MappingHash == "" || spec.Target.DefinitionID == "" || len(spec.Effects) == 0 || len(spec.Effects) > limits.Mutations {
			return conversionOption{}, fmt.Errorf("invalid core cache projection identity or effect count")
		}
		compiler := expressionCompiler{limits: limits, references: spec.Expressions, resolving: map[string]bool{}, used: map[string]bool{}}
		plan := &compiledRequestProjection{coreVersion: spec.CoreVersion, target: spec.Target, native: spec.Native}
		seen := map[string]bool{}
		for index, effect := range spec.Effects {
			if !definitionIdentifier.MatchString(effect.ID) || seen[effect.ID] {
				return conversionOption{}, fmt.Errorf("cache projection requires unique effect IDs")
			}
			seen[effect.ID] = true
			if !isRequestProjectionScope(effect.Scope) {
				return conversionOption{}, fmt.Errorf("core projection requires a supported semantic scope")
			}
			if err := validateSemanticEffectScope(EncodeRequest, effect); err != nil {
				return conversionOption{}, err
			}
			condition, err := compiler.compilePlan(*effect.When, fmt.Sprintf("/value/core/effects/%d/when", index), expressionScope{}, 1)
			if err != nil {
				return conversionOption{}, err
			}
			if !isAssignable(condition.expression.result, BooleanType) || !localProjectionCondition(condition) {
				return conversionOption{}, fmt.Errorf("cache projection when must be a local boolean condition")
			}
			whenCode, err := compiler.compileRuntimeExpression(condition)
			if err != nil {
				return conversionOption{}, err
			}
			entry := compiledSemanticEffect{id: effect.ID, kind: effect.Kind, path: effect.Path, scope: effect.Scope, whenCode: whenCode, severity: effect.Severity, reason: effect.Reason, defaultValue: effect.Default}
			if effect.Scope == requestFieldScope {
				entry.corePointer, _ = parsePointer(effect.Path)
				entry.clearField, _ = compileRequestFieldClear(effect.Path)
			}
			plan.effects = append(plan.effects, entry)
			if len(plan.groups) == 0 || plan.groups[len(plan.groups)-1].scope != effect.Scope {
				plan.groups = append(plan.groups, requestProjectionGroup{scope: effect.Scope, start: index, end: index + 1})
			} else {
				plan.groups[len(plan.groups)-1].end = index + 1
			}
		}
		options.corePlan = plan
		options.Core = nil
		compiler.releaseGraph()
	}
	return conversionOption{raw: raw, value: options}, nil
}

func (c *CompiledConversion) requestProjectionError(rule ConversionRule, route ConversionContext, path string, code IssueCode, reason string) error {
	return candidateFailure(IssuesError([]ConversionIssue{{Code: code, Severity: SeverityError, Fidelity: "rejected", Protocol: route.Target, Direction: EncodeRequest, Stage: "conversion.request", Path: path, Reason: reason, RuleID: rule.ID, PolicyHash: c.Hash, PolicyRevision: c.RuleRevisions[rule.ID], Evidence: c.Origins[rule.ID]}}))
}

// --- conversion_request_projection.go ---

type requestProjectionOptions struct {
	Core     *requestProjectionSpec `json:"core,omitempty"`
	corePlan *compiledRequestProjection
}

// Hint validation runs before authored rules and projection can remove fields.
func validateRequestHints(req *Request) error {
	return validateRequestIntentShapes(req)
}

func validateRequestIntentShapes(req *Request) error {
	return validateRequestIntentRegions(req, nil)
}

func validateRequestIntentRegions(req *Request, content requestCacheRegions) error {
	for i, tool := range req.Tools {
		if value := tool.Options["eager_input_streaming"]; ValidateToolStreamOption(value, "") != nil {
			// Formatting is needed only on failure. Re-run the original validator
			// with its owned path so its diagnostic stays byte-identical.
			return ValidateToolStreamOption(value, fmt.Sprintf("/tools/%d/options/eager_input_streaming", i))
		}
		if value := tool.Options["strict"]; !value.IsZero() && !value.IsNull() {
			var strict bool
			if value.Decode(&strict) != nil {
				return streamIssue(InvalidInput, fmt.Sprintf("/tools/%d/options/strict", i), "tool strict must be a boolean or null")
			}
		}
		if value := tool.Options["strictDefault"]; !value.IsZero() && !value.IsString("automatic") && !value.IsString("disabled") {
			return streamIssue(InvalidInput, fmt.Sprintf("/tools/%d/options/strictDefault", i), "tool strictness default must be automatic or disabled")
		}
	}
	return walkRequestCaches(req, content, func(intents *[]CacheIntent, at diagnosticPath) error {
		for i, intent := range *intents {
			path := at.index(i)
			switch intent.Kind {
			case "key", "retention":
				var value string
				if intent.Value.IsZero() || (!intent.Value.IsNull() && intent.Value.Decode(&value) != nil) {
					return streamIssue(InvalidInput, path.suffix("/value").String(), "cache hint must be a string or null")
				}
				if !intent.TTL.IsZero() || intent.Resource != nil {
					return streamIssue(InvalidInput, path.String(), "cache key and retention cannot carry TTL or a resource")
				}
			case "breakpoint":
				if intent.Resource != nil {
					return streamIssue(InvalidInput, path.String(), "cache breakpoint cannot carry a resource")
				}
				if intent.Value.IsNull() {
					if !intent.TTL.IsZero() {
						return streamIssue(InvalidInput, path.suffix("/ttl").String(), "a null policy cannot contain TTL")
					}
					continue
				}
				fields, err := intent.Value.ReadObject()
				if err != nil {
					return streamIssue(InvalidInput, path.suffix("/value").String(), "cache policy must be an object or null")
				}
				var kind, ttl string
				if fields["type"].IsZero() || fields["type"].IsNull() || fields["type"].Decode(&kind) != nil || kind == "" {
					return streamIssue(InvalidInput, path.suffix("/value/type").String(), "cache policy type must be a nonempty string")
				}
				if !fields["ttl"].IsZero() {
					return streamIssue(InvalidInput, path.suffix("/value/ttl").String(), "move ttl to the cache intent's ttl field")
				}
				if !intent.TTL.IsZero() && !intent.TTL.IsNull() && intent.TTL.Decode(&ttl) != nil {
					return streamIssue(InvalidInput, path.suffix("/ttl").String(), "breakpoint TTL must be a string or null")
				}
			}
		}
		return nil
	})
}

type requestCacheRegions func(diagnosticPath, func(*[]CacheIntent, diagnosticPath) error) error

func walkRequestCaches(req *Request, content requestCacheRegions, visit func(*[]CacheIntent, diagnosticPath) error) error {
	var buffer [256]byte
	root := diagnosticPath(buffer[:0])
	if err := visit(&req.Cache, root.suffix("/cache")); err != nil {
		return err
	}
	for index := range req.Tools {
		if err := visit(&req.Tools[index].Cache, root.suffix("/tools").index(index).suffix("/cache")); err != nil {
			return err
		}
	}
	if content != nil {
		return content(root.suffix("/content"), visit)
	}
	var walk func([]Node, diagnosticPath) error
	walk = func(nodes []Node, at diagnosticPath) error {
		for index := range nodes {
			node := &nodes[index]
			path := at.index(index)
			if err := visit(&node.Cache, path.suffix("/cache")); err != nil {
				return err
			}
			if err := walk(node.Children, path.suffix("/children")); err != nil {
				return err
			}
			if err := walk(node.ReasoningContent, path.suffix("/reasoningContent")); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(req.Content, root.suffix("/content"))
}

func (c *CompiledConversion) requestProjection(ctx context.Context, req *Request, route ConversionContext, rule ConversionRule, sink *DiagnosticSink) (bool, error) {
	opts, optionErr := readConversionOption[requestProjectionOptions](c, rule)
	if err := optionErr; err != nil {
		return false, err
	}
	return c.projectRequestIntentsTracked(ctx, req, route, rule, opts.corePlan, sink)
}

// --- conversion_response_model.go ---

func (route ConversionContext) AttributeResponseFailure(err error, response *Response, wire Value) error {
	return route.attributeObservedFieldFailure(err, response, wire)
}

// WithResponseObservations captures only the fields declared by both mappings;
// it does not retain the request or response body in conversion context.
func (route ConversionContext) WithResponseObservations(ingress, upstream *Compiled, outbound, source []byte) (ConversionContext, error) {
	route.fieldObservations = nil
	if route.Transport != HTTPJSON || !hasFieldObservationPair(ingress, upstream) {
		return route, nil
	}
	request, err := ParseValue(outbound)
	if err != nil {
		return route, err
	}
	route, err = route.WithRequestObservations(ingress, upstream, request)
	if err != nil {
		return route, err
	}
	return route.WithObservedResponseFields(source)
}

// WithRequestObservations snapshots declared fields from the final outbound wire.
// No request body has to survive provider I/O for later response attribution.
func (route ConversionContext) WithRequestObservations(ingress, upstream *Compiled, outbound Value) (ConversionContext, error) {
	route.fieldObservations = nil
	return route.observeRequestFields(ingress, upstream, outbound)
}

// WithObservedResponseFields completes a dispatch-time snapshot without mutating
// a reusable route. Absence remains distinct from null or an invalid model.
func (route ConversionContext) WithObservedResponseFields(source []byte) (ConversionContext, error) {
	return route.observeResponseFields(source)
}

// WithObservedResponseValue observes an already validated immutable provider snapshot.
func (route ConversionContext) WithObservedResponseValue(source Value) (ConversionContext, error) {
	return route.observeResponseValue(source)
}

// ProjectCollectedResponse applies only controls declared for collection.
// Delivery-only response rules do not change the collector's provider semantics.
func (c *CompiledConversion) ProjectCollectedResponse(ctx context.Context, response *Response, route ConversionContext, sink *DiagnosticSink) (*Response, error) {
	if c == nil {
		return response, nil
	}
	copy := *response
	for _, rule := range c.Policy.Rules {
		if !rule.Enabled || rule.Phase != ConversionResponse || !rule.Match.matches(route, Value{}) {
			continue
		}
		if rule.Action == "core_controls" {
			options, err := readConversionOption[coreControlOptions](c, rule)
			if err != nil {
				return nil, err
			}
			if options.Collection {
				if _, err := c.applySelectedCoreControls(ctx, &copy, route, rule, sink, true); err != nil {
					return nil, err
				}
			}
		}
	}
	return &copy, nil
}

// --- conversion_response_shape.go ---

type DeliveryState struct {
	ID      Value
	Created Value
}

func NewDeliveryState() *DeliveryState {
	created, _ := EncodeValue(time.Now().Unix())
	return &DeliveryState{ID: StringValue("resp_" + rand.Text()), Created: created}
}

func copyObject(o Object) Object {
	copy := Object{}
	for k, v := range o {
		copy[k] = v
	}
	return copy
}

// --- conversion_source_stream.go ---

type SourceFrame struct {
	Value    Value
	Metadata Object
	Ordinal  int
}

// SourceEventState holds at most one opening frame before source validation.
// Its matching and corrections come entirely from the pinned source Mapping.
type SourceEventState struct {
	retention      streamReservation
	conversion     *CompiledConversion
	route          ConversionContext
	source         *Compiled
	sink           *DiagnosticSink
	limits         Limits
	rule           ConversionRule
	options        sourcePreludeOptions
	pending        *SourceFrame
	bytes, ordinal int
	isClosed       bool
	isReleased     bool
	single         [1]SourceFrame
}

// NewSourceEventState binds source rules to one immutable source and route.
func NewSourceEventState(conversion *CompiledConversion, route ConversionContext, source *Compiled, sink *DiagnosticSink) *SourceEventState {
	limits := source.limits
	if conversion != nil {
		limits = intersectControlLimits(limits, conversion.limits)
	}
	return &SourceEventState{conversion: conversion, route: route, source: source, sink: sink, limits: limits, isClosed: conversion == nil || len(conversion.sourcePreludes) == 0}
}

// Push returns frames in provider order; a first match may wait for one frame.
// Rewriting occurs before the independent source lifecycle accepts either frame.
func (state *SourceEventState) Push(ctx context.Context, value Value, metadata Object) (frames []SourceFrame, err error) {
	defer func() {
		if err != nil {
			state.Finish(err)
			err = resourceIssue(err, state.source.identity, DecodeEvent, "conversion.source_event")
		}
	}()
	if state.isReleased {
		return nil, operationMetadataError("/state", "released source normalization cannot resume")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state.ordinal++
	frame := SourceFrame{Value: value, Metadata: metadata, Ordinal: state.ordinal}
	if state.isClosed {
		state.single[0] = frame
		return state.single[:1], nil
	}
	if state.pending == nil {
		return state.holdFirst(ctx, frame)
	}
	first := *state.pending
	state.clearPending()
	state.isClosed = true
	matched, err := state.matches(ctx, state.options.next, value)
	if err != nil || !matched {
		return []SourceFrame{first, frame}, err
	}
	evaluation := state.evaluation(ctx, value, first.Value)
	matched, err = evaluateSourcePreludePredicate(state.options.when, evaluation)
	if err != nil || !matched {
		return []SourceFrame{first, frame}, err
	}
	if err := state.validateFrame(ctx, value); err != nil {
		return nil, err
	}
	mutations, err := state.replacements(evaluation, first.Value)
	if err != nil {
		return nil, err
	}
	if len(mutations) == 0 {
		return []SourceFrame{first, frame}, nil
	}
	corrected, err := ApplyMutations(first.Value, mutations, state.limits)
	if err != nil {
		return nil, err
	}
	if err := state.validateFrame(ctx, corrected); err != nil {
		return nil, err
	}
	for _, mutation := range mutations {
		if err := state.conversion.controlDiagnostic(state.rule, state.route, controlDiagnosticInfo{Kind: "degrade", Path: mutation.Path, Attribution: "source"}, state.options.Prelude.Reason, state.sink); err != nil {
			return nil, err
		}
	}
	first.Value = corrected
	return []SourceFrame{first, frame}, nil
}

func (state *SourceEventState) holdFirst(ctx context.Context, frame SourceFrame) ([]SourceFrame, error) {
	limits := state.limits
	for _, rule := range state.conversion.sourcePreludes {
		if !rule.Match.matchesRoute(state.route) {
			continue
		}
		options := state.conversion.options[rule.ID].value.(sourcePreludeOptions)
		if options.Source != state.source.identity || state.route.Source != state.source.identity || options.DecoderHash != state.source.mappings[DecodeEvent].definitionHash {
			return nil, operationMetadataError("/sourcePrelude", "source normalization does not match the pinned decoder and route")
		}
		state.options = options
		state.limits = intersectControlLimits(limits, options.Limits)
		matched, err := state.matches(ctx, options.first, frame.Value)
		if err != nil {
			return nil, err
		}
		if !matched {
			continue
		}
		if err := state.validateFrame(ctx, frame.Value); err != nil {
			return nil, err
		}
		metadata, err := EncodeValue(frame.Metadata)
		if err != nil {
			return nil, err
		}
		bytes := frame.Value.Len() + metadata.Len()
		if bytes > state.limits.BufferBytes {
			return nil, resourceFailure("source_prelude", "bytes", state.limits.BufferBytes, bytes)
		}
		if err := state.retention.check(1, bytes); err != nil {
			return nil, err
		}
		frame.Metadata = maps.Clone(frame.Metadata)
		for key, value := range frame.Metadata {
			frame.Metadata[key] = Value{raw: strings.Clone(value.raw)}
		}
		state.pending, state.rule, state.bytes = &frame, rule, bytes
		state.retention.commit(1, bytes)
		return nil, nil
	}
	state.limits = limits
	state.isClosed = true
	return []SourceFrame{frame}, nil
}

func (state *SourceEventState) matches(ctx context.Context, match compiledSourceFrameMatch, value Value) (bool, error) {
	if err := match.schema.validate(ctx, value, "/frame", state.limits); err != nil {
		var limit *ResourceLimitError
		if errors.As(err, &limit) || ctx.Err() != nil {
			return false, err
		}
		return false, nil
	}
	return evaluateSourcePreludePredicate(match.when, state.evaluation(ctx, value, value))
}

func evaluateSourcePreludePredicate(program runtimeExpression, state evaluation) (bool, error) {
	if !program.isBound() {
		return true, nil
	}
	value, err := program.evaluate(state)
	if err != nil {
		return false, err
	}
	return readBoolean(value)
}

func (state *SourceEventState) evaluation(ctx context.Context, input, root Value) evaluation {
	observed := evaluation{ctx: ctx, input: input, root: root, valueReader: &valueReader{}, bindings: make([]JSONOutput, state.options.bindingSlots), budget: &evaluationBudget{limits: state.limits, stepLimit: state.limits.Nodes}}
	observed.observeDocument(ctx, DecodeEvent)
	return observed
}

func (state *SourceEventState) replacements(evaluation evaluation, first Value) ([]Mutation, error) {
	var updates []Mutation
	for _, update := range state.options.updates {
		value, err := update.value.evaluate(evaluation)
		if err != nil {
			return nil, err
		}
		previous, err := readValuePointer(first, update.pointer)
		if err != nil {
			return nil, err
		}
		if value.IsZero() || previous.IsZero() {
			return nil, operationMetadataError(update.path, "source prelude may only replace present fields with present values")
		}
		if !equalValues(previous, value) {
			updates = append(updates, Mutation{Op: ReplaceValue, Path: update.path, Value: value})
		}
	}
	return updates, nil
}

func (state *SourceEventState) validateFrame(ctx context.Context, frame Value) error {
	return state.source.validateSelectedWireContract(ctx, DecodeEvent, frame, nil, state.limits, state.source.selectFinalWireContract(DecodeEvent))
}

// Finish releases a pending original frame only on clean EOF.
// Transport errors and cancellation discard it without replacing their cause.
func (state *SourceEventState) Finish(readErr error) []SourceFrame {
	pending := state.pending
	state.clearPending()
	state.isClosed = true
	if pending != nil && readErr == nil {
		return []SourceFrame{*pending}
	}
	return nil
}

func (state *SourceEventState) clearPending() {
	state.pending, state.bytes = nil, 0
	state.retention.commit(0, 0)
}

// Release drops the bounded pending frame and ends this owner permanently.
func (state *SourceEventState) Release() {
	state.Finish(context.Canceled)
	state.isReleased = true
	state.retention.release()
}

func (state *SourceEventState) bindStreamBudget(budget *StreamBudget) error {
	if state.isReleased {
		return operationMetadataError("/state", "released source normalization cannot join a stream budget")
	}
	budget.constrain(state.limits)
	items := 0
	if state.pending != nil {
		items = 1
	}
	return state.retention.bind(budget, items, state.bytes)
}

// Sequence applies the same source normalization to a bounded preview array.
func (state *SourceEventState) Sequence(ctx context.Context, input Value) (Value, error) {
	frames, err := readArray(input)
	if err != nil || input.IsNull() {
		return Value{}, streamIssue(InvalidInput, "/input", "source_event requires an array of wire frames")
	}
	output := []Value{}
	bytes := 0
	appendFrames := func(batch []SourceFrame) error {
		for _, frame := range batch {
			bytes += frame.Value.Len()
			if bytes > state.limits.BufferBytes {
				return resourceFailure("source_prelude", "bytes", state.limits.BufferBytes, bytes)
			}
			output = append(output, frame.Value)
		}
		return nil
	}
	for _, frame := range frames {
		batch, err := state.Push(ctx, frame, nil)
		if err != nil {
			return Value{}, err
		}
		if err := appendFrames(batch); err != nil {
			state.Finish(err)
			return Value{}, err
		}
	}
	if err := appendFrames(state.Finish(nil)); err != nil {
		return Value{}, err
	}
	return EncodeValue(output)
}

// --- conversion_state.go ---

type conversionState struct {
	wire                  Value
	document              any
	limits                Limits
	isStrict              bool
	needsEncoding         bool
	contextValid          bool // Private owned document only; invalidated on every possible edit.
	checkedLimits         Limits
	mutated               bool
	cache                 *semanticCache
	resolvedModelControls *modelControlExecution
	auxiliary             *sourceFrameReceipt
	omittedAuxiliary      *omittedEventReceipt
	control               *controlEventReceipt
	omittedControl        *omittedEventReceipt
	rangeAssociations     map[string]string
}

func (state *conversionState) validateContext(phase ConversionPhase) error {
	if phase != ConversionIngress && phase != ConversionRequest {
		return nil
	}
	if err := state.load(phase, false); err != nil {
		return err
	}
	if state.contextValid {
		return nil
	}
	if err := validateRequestContext(state.document.(*Request)); err != nil {
		return err
	}
	state.contextValid = true
	return nil
}

func (state *conversionState) accepts(phase ConversionPhase, rule ConversionRule) bool {
	if rule.Action == "provider_signature" {
		return phase == ConversionRequest
	}
	if rule.Action == "auxiliary_event" || rule.Action == "control_event" || rule.Action == "buffer_node" {
		return phase == ConversionEvent
	}
	if rule.Action == "core_controls" || rule.Action == "continuation_recovery" {
		return phase == ConversionRequest || phase == ConversionResponse || phase == ConversionEvent
	}
	return phase == ConversionRequest && (rule.Action == "model_controls" || rule.Action == "request_projection")
}

func (state *conversionState) load(phase ConversionPhase, strict bool) error {
	if state.document != nil && (!strict || state.isStrict) {
		return nil
	}
	var document any
	var err error
	if strict {
		// The wire is already validated JSON. Direct writers retain the root's
		// borrowing threshold and recover the contract decoder's exact errors.
		output := JSONLeaf(state.wire)
		switch phase {
		case ConversionIngress, ConversionRequest:
			document, err = decodeCoreRequestOutput(output)
		case ConversionResponse:
			document, err = decodeCoreResponseOutput(output)
		case ConversionEvent:
			document, err = decodeCoreEventOutput(output)
		default:
			panic("strict conversion requires a semantic phase")
		}
	} else {
		switch phase {
		case ConversionIngress, ConversionRequest:
			document = &Request{}
		case ConversionResponse:
			document = &Response{}
		case ConversionEvent:
			document = &Event{}
		}
		err = state.wire.Decode(document)
	}
	if err != nil {
		return err
	}
	restoreRangeAssociations(document, state.rangeAssociations)
	state.rangeAssociations = nil
	if phase == ConversionEvent {
		if err := restoreProtectedEvent(document.(*Event), state.auxiliary, state.omittedAuxiliary, state.control, state.omittedControl, true); err != nil {
			return err
		}
	}
	state.document, state.isStrict, state.contextValid = document, strict, false
	return nil
}

func (state *conversionState) apply(ctx context.Context, c *CompiledConversion, phase ConversionPhase, rule ConversionRule, route ConversionContext, sink *DiagnosticSink) error {
	isNodeRule := rule.Action == "provider_signature"
	if !isNodeRule && !state.matches(rule.Match, route) {
		return nil
	}
	if rule.Action == "buffer_node" {
		return nil
	}
	isStrict := isNodeRule || rule.Action == "core_controls" || phase == ConversionRequest
	if err := state.load(phase, isStrict); err != nil {
		return err
	}
	if state.cache == nil {
		state.cache = &semanticCache{limits: state.limits}
	}
	var err error
	shouldEncode := true
	wireMutated := true
	if rule.Action == "control_event" {
		event := state.document.(*Event)
		shouldEncode, err = c.applyControlEvent(event, route, rule, sink)
		state.control, state.omittedControl = event.controlReceipt, event.omittedControl
		wireMutated = shouldEncode
	} else if rule.Action == "auxiliary_event" {
		event := state.document.(*Event)
		shouldEncode, err = c.applyPolicyAuxiliary(event, route, rule, sink)
		state.auxiliary, state.omittedAuxiliary = event.auxiliary, event.omittedAuxiliary
		wireMutated = shouldEncode
	} else if rule.Action == "continuation_recovery" {
		shouldEncode, err = c.applyContinuationRecovery(ctx, state.document, route, rule, sink)
		wireMutated = shouldEncode
	} else if rule.Action == "core_controls" {
		shouldEncode, wireMutated, err = c.applyCoreControls(ctx, state.document, route, rule, sink)
		if event, ok := state.document.(*Event); ok {
			state.auxiliary, state.omittedAuxiliary, state.control, state.omittedControl = event.auxiliary, event.omittedAuxiliary, event.controlReceipt, event.omittedControl
		}
	} else if isNodeRule {
		shouldEncode, err = c.applyNodeObject(ctx, phase, state.document, route, sink, rule, state.cache)
		wireMutated = shouldEncode
	} else if rule.Action == "model_controls" {
		state.resolvedModelControls, err = c.applyModelControls(ctx, state.document.(*Request), route, rule, sink)
		shouldEncode = state.resolvedModelControls != nil && state.resolvedModelControls.hasChanges
		wireMutated = shouldEncode
	} else {
		shouldEncode, err = c.requestProjection(ctx, state.document.(*Request), route, rule, sink)
		wireMutated = shouldEncode
	}
	if err != nil {
		return err
	}
	if !shouldEncode {
		return nil
	}
	if !wireMutated {
		// Metadata-only updates (such as responsesStorage effective flags)
		// cannot alter resource limits, context validity, or normalized wire
		// payloads; mark the cached wire stale without re-walking the document.
		state.needsEncoding, state.isStrict = true, true
		state.wire = Value{}
		return nil
	}
	state.contextValid = false
	state.checkedLimits = Limits{}
	state.mutated = true
	if request, ok := state.document.(*Request); ok {
		// A possible edit invalidates the owned-state pass. A decode witness
		// survives only if exact comparison proves the entire input unchanged.
		// Unknown edits drop it rather than trusting a rule's action label.
		if !requestContextUnchanged(request) {
			request.verdict = nil
		}
	}
	if err := state.cache.check(state.document, state.limits); err != nil {
		return err
	}
	switch doc := state.document.(type) {
	case *Request:
		normalizeCoreRequest(doc, state.cache)
	case *Response:
		normalizeCoreResponse(doc, state.cache)
	case *Event:
		normalizeCoreEvent(doc, state.cache)
	default:
		state.cache.normalizeDocument(reflect.ValueOf(state.document), typedLimitPlans[reflect.TypeOf(state.document)])
	}
	if phase == ConversionEvent {
		if err := restoreProtectedEvent(state.document.(*Event), state.auxiliary, state.omittedAuxiliary, state.control, state.omittedControl, true); err != nil {
			return err
		}
	}
	state.needsEncoding, state.isStrict = true, true
	state.wire = Value{} // The owned document now contains the complete current value.
	return nil
}

func (state *conversionState) matches(match ConversionMatch, route ConversionContext) bool {
	if !state.needsEncoding {
		// A validation-only decode may have discarded unknown fields. Until a
		// typed action replaces the wire, presence still observes that wire.
		return match.matches(route, state.wire)
	}
	return match.matchesSemantic(route, state.document)
}

func (state *conversionState) flush() (Value, error) {
	if !state.needsEncoding {
		return state.wire, nil
	}
	value, err := encodeSemanticWithin(state.document, state.limits)
	if err != nil {
		return Value{}, err
	}
	state.wire, state.needsEncoding = value, false
	return value, nil
}

// --- conversion_stream.go ---

type EventInvocation struct {
	Event               Event
	Values              Object
	ClientOutput        *ClientOutput
	InterleavedThinking bool
	Route               ConversionContext
}

func (invocation EventInvocation) deliveryOptions(options EvaluationContext) EvaluationContext {
	options.Values = invocation.Values
	options.ClientOutput = invocation.ClientOutput
	options.InterleavedThinking = invocation.InterleavedThinking
	return options
}

// ConversionEventState belongs to one upstream attempt. Waiting retains the
// original event order, including interleaved parallel tools, under fixed caps.
// A response terminator closes implicit nodes; an error never flushes partial
// arguments as a successfully completed tool call.
type ConversionEventState struct {
	retention          streamReservation
	conversion         *CompiledConversion
	route              ConversionContext
	pending            []EventInvocation
	open               map[string]bool
	bytes              int
	openBytes          int
	invocationBytes    int
	Buffered           bool
	isReleased         bool
	hasResponseStarted bool
	hasBufferNode      bool
	single             [1]EventInvocation
}

func NewConversionEventState(c *CompiledConversion, route ConversionContext) *ConversionEventState {
	if route.Delivery == nil {
		route.Delivery = NewDeliveryState()
	}
	hasBuffer := false
	if c != nil {
		for _, r := range c.phases[ConversionEvent] {
			if r.Action == "buffer_node" {
				hasBuffer = true
				break
			}
		}
	}
	return &ConversionEventState{conversion: c, route: route, open: map[string]bool{}, hasBufferNode: hasBuffer}
}

func (s *ConversionEventState) Push(event Event) ([]Event, error) {
	return s.PushContext(context.Background(), event)
}

// PushContext preserves source order while waiting only for declared resources
// that need a completed, authenticated entity.
func (s *ConversionEventState) PushContext(ctx context.Context, event Event) ([]Event, error) {
	queued, err := s.PushFrame(ctx, event, EvaluationContext{}, s.route)
	if err != nil || len(queued) == 0 {
		return nil, err
	}
	events := make([]Event, len(queued))
	for index := range queued {
		events[index] = queued[index].Event
	}
	return events, nil
}

// PushFrame returns released events in source order with their own metadata
// and frame-usage observations, not those of the frame that unblocked them.
func (s *ConversionEventState) PushFrame(ctx context.Context, event Event, options EvaluationContext, route ConversionContext) (events []EventInvocation, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.isReleased {
		return nil, streamIssue(InvalidAssociation, "/state", "released conversion events cannot resume")
	}
	if len(s.pending) == 0 && len(s.open) == 0 && !s.hasBufferNode && event.continuation == nil &&
		(s.conversion == nil || len(s.conversion.preludes) == 0 || s.hasResponseStarted) {
		if s.retention.budget != nil {
			if err := s.commitRetention(); err != nil {
				return nil, err
			}
		}
		route.Delivery = s.route.Delivery
		s.single[0] = EventInvocation{Event: event, Values: options.Values, ClientOutput: options.ClientOutput, InterleavedThinking: options.InterleavedThinking, Route: route}
		return s.single[:1], nil
	}
	hasResponseStarted := s.hasResponseStarted
	defer func() {
		hasGeneratedPrelude := false
		if err == nil && len(events) != 0 && s.conversion != nil && len(s.conversion.preludes) != 0 && !hasResponseStarted {
			semantic := make([]Event, len(events))
			for index := range events {
				semantic[index] = events[index].Event
			}
			semantic, hasResponseStarted, err = s.conversion.prependResponse(ctx, semantic, events[0].Route)
			if len(semantic) > len(events) && err == nil {
				for index, generated := range semantic {
					if generated.prelude == nil {
						continue
					}
					origin := events[index]
					events = append(events, EventInvocation{})
					copy(events[index+1:], events[index:])
					origin.Event = generated
					events[index] = origin
					break
				}
				hasGeneratedPrelude = true
			}
		}
		if err == nil && s.retention.budget != nil {
			err = s.commitRetention()
			if err != nil {
				events = nil
			}
		}
		if err == nil {
			s.hasResponseStarted = hasResponseStarted
			s.Buffered = s.Buffered || hasGeneratedPrelude
		}
	}()
	route.Delivery = s.route.Delivery
	invocation := EventInvocation{Event: event, Values: options.Values, ClientOutput: options.ClientOutput, InterleavedThinking: options.InterleavedThinking, Route: route}
	if s.conversion == nil {
		return []EventInvocation{invocation}, nil
	}
	if event.Type == OperationFailed || event.Type == OperationCancelled {
		// A real failure ends waiting without publishing partial buffered items.
		clear(s.open)
		s.openBytes = 0
		s.pending, s.bytes, s.invocationBytes = nil, 0, 0
		return []EventInvocation{invocation}, nil
	}
	wait := false
	if event.Type == ItemStarted && event.Item != nil {
		var value Value
		encoded := false
		for _, r := range s.conversion.phases[ConversionEvent] {
			if r.Action != "buffer_node" || (r.Match.NodeKind != "" && r.Match.NodeKind != event.Item.Kind) {
				continue
			}
			if !encoded {
				value, _ = EncodeValue(event.Item)
				encoded = true
			}
			if r.Match.matches(route, value) {
				wait = true
			}
		}
	}
	key := event.ItemID.raw
	if key == "" && event.Index != nil {
		key = fmt.Sprintf("index:%d", *event.Index)
	}
	if wait {
		if len(s.open) >= s.conversion.limits.StateItems {
			return nil, streamIssue(LimitExceeded, "/conversion/events", "waiting node limit exceeded")
		}
		s.setOpen(key, true)
		s.Buffered = true
	}
	if entity := event.continuation; entity != nil {
		key := "continuation:" + entity.key
		if entity.isComplete {
			s.setOpen(key, false)
		} else if event.Item != nil && HasContinuationState(*event.Item) {
			needsRecovery, err := s.conversion.NeedsContinuationRecovery(ctx, ConversionEvent, *event.Item, route)
			if err != nil {
				return nil, err
			}
			if needsRecovery && !s.open[key] {
				if len(s.open) >= s.conversion.limits.StateItems {
					return nil, streamIssue(LimitExceeded, "/conversion/events", "waiting node limit exceeded")
				}
				s.setOpen(key, true)
				s.Buffered = true
			}
		}
	}
	if len(s.pending) == 0 && len(s.open) == 0 {
		return []EventInvocation{invocation}, nil
	}
	raw, err := EncodeValue(event)
	if err != nil {
		return nil, err
	}
	bytes := raw.Len()
	if len(s.pending) >= s.conversion.limits.Nodes || bytes > semanticLimits(s.conversion.limits).BufferBytes-s.bytes {
		return nil, streamIssue(LimitExceeded, "/conversion/events", "waiting event buffer exceeded")
	}
	if err := s.retention.check(len(s.pending)+1, s.retainedBytes()+bytes); err != nil {
		return nil, err
	}
	physical := semanticLimits(DefaultLimits()).BufferBytes
	invocationBytes := 0
	for key, value := range invocation.Values {
		invocationBytes += len(key) + value.Len()
	}
	if output := invocation.ClientOutput; output != nil {
		invocationBytes += output.RawStreamOptions.Len()
		if storage := output.ResponsesStorage; storage != nil {
			invocationBytes += storage.Raw.Len() + len(storage.SourceCodec)
		}
	}
	if invocationBytes > physical-s.invocationBytes {
		return nil, resourceFailure("stream", "waiting_event_retained_bytes", max(physical-s.invocationBytes, 0), invocationBytes)
	}
	if invocation.Values != nil {
		owned := make(Object, len(invocation.Values))
		for key, value := range invocation.Values {
			owned[strings.Clone(key)] = Value{raw: strings.Clone(value.raw)}
		}
		invocation.Values = owned
	}
	s.bytes += bytes
	s.invocationBytes += invocationBytes
	invocation.Event = cloneCoreEvent(event)
	invocation.ClientOutput = cloneCoreClientOutputPointer(invocation.ClientOutput)
	if output := invocation.ClientOutput; output != nil {
		output.RawStreamOptions.raw = strings.Clone(output.RawStreamOptions.raw)
		if storage := output.ResponsesStorage; storage != nil {
			storage.Raw.raw = strings.Clone(storage.Raw.raw)
			storage.SourceCodec = strings.Clone(storage.SourceCodec)
		}
	}
	s.pending = append(s.pending, invocation)
	if event.Type == ItemFinished {
		s.setOpen(key, false)
	}
	if event.Type == ResponseFinished {
		clear(s.open)
		s.openBytes = 0
	}
	if len(s.open) > 0 {
		return nil, nil
	}
	out := s.pending
	s.pending = nil
	s.bytes, s.invocationBytes = 0, 0
	return out, nil
}

// DeliveryFrameEvents makes same-frame usage available before message_start.
// Provider event order and provider accounting remain unchanged.
func DeliveryFrameEvents(events []Event) []Event {
	usage := map[Value]*Usage{}
	identities := map[Value]bool{}
	identity := func(event Event) Value {
		if !event.ResponseID.IsZero() && !event.ResponseID.IsNull() {
			return event.ResponseID
		}
		if event.Response != nil && !event.Response.ID.IsNull() {
			return event.Response.ID
		}
		return Value{}
	}
	for _, event := range events {
		id := identity(event)
		if !id.IsZero() {
			identities[id] = true
		}
		usage[id] = MergeUsage(usage[id], event.Usage)
		if event.Response != nil {
			usage[id] = MergeUsage(usage[id], event.Response.Usage)
		}
	}
	copy := append([]Event(nil), events...)
	for i := range copy {
		if copy[i].Type == ResponseStarted {
			id := identity(copy[i])
			counts := usage[id]
			if !id.IsZero() && len(identities) == 1 {
				counts = MergeUsage(counts, usage[Value{}])
			}
			if counts == nil {
				continue
			}
			response := Response{SchemaVersion: copy[i].SchemaVersion}
			if copy[i].Response != nil {
				response = *copy[i].Response
			}
			response.Usage = MergeUsage(response.Usage, counts)
			copy[i].Response = &response
		}
	}
	return copy
}

// Drain checks that every explicitly buffered node has completed.
// Wire terminal buffering belongs to the target Mapping's stream state.
func (s *ConversionEventState) Drain() ([]Event, error) {
	return nil, s.Finish()
}

func (s *ConversionEventState) Finish() error {
	if s.isReleased {
		return streamIssue(InvalidAssociation, "/state", "released conversion events cannot finish")
	}
	if budget := s.retention.budget; budget != nil {
		if err := budget.Check(); err != nil {
			return err
		}
	}
	if len(s.pending) > 0 || len(s.open) > 0 {
		return streamIssue(InvalidAssociation, "/conversion/events", "stream ended with incomplete waiting nodes")
	}
	return nil
}

// Release discards waiting events without publishing them as completed input.
func (s *ConversionEventState) Release() {
	s.retention.release()
	*s = ConversionEventState{isReleased: true}
}

func ContinuationResourceKey(resource Resource) string {
	value, _ := EncodeValue(resource)
	return "continuation-resource:" + hashValue(value)
}

// --- conversion_tool_results.go ---

func validateToolResultErrors(nodes []Node, at string) error {
	var buffer [256]byte
	return validateToolResultErrorsPath(nodes, append(diagnosticPath(buffer[:0]), at...))
}

func validateToolResultErrorsPath(nodes []Node, at diagnosticPath) error {
	for i, n := range nodes {
		if err := validateToolResultErrorNode(n, at.index(i)); err != nil {
			return err
		}
	}
	return nil
}

func validateToolResultErrorNode(node Node, path diagnosticPath) error {
	if node.Kind == ToolResultNode {
		fields, _ := node.Status.ReadObject()
		if value := fields["isError"]; !value.IsZero() {
			var flag bool
			if value.IsNull() || value.Decode(&flag) != nil {
				return streamIssue(InvalidInput, path.suffix("/status/isError").String(), "tool error flag must be a boolean")
			}
		}
	}
	if err := validateToolResultErrorsPath(node.Children, path.suffix("/children")); err != nil {
		return err
	}
	return validateToolResultErrorsPath(node.ReasoningContent, path.suffix("/reasoningContent"))
}
