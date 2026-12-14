package protocol

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/invopop/jsonschema"
)

// --- authoring.go ---

var ErrDirectPhaseEvaluationUnsupported = errors.New("direct phase evaluation is not supported in DSL 3; use a bound conversion workflow")

// PrepareAuthoredPackage is the read-only authoring boundary for current and
// migratable sources. Compilation is not evidence and this call never saves.
func (service *Service) PrepareAuthoredPackage(value Value) (Value, *Compiled, *PackageMigration, []ConversionIssue) {
	migrated, receipt, err := service.compiler.MigratePackage(value)
	if err != nil {
		var conversion *ConversionError
		if errors.As(err, &conversion) {
			return Value{}, nil, nil, conversion.Issues
		}
		return Value{}, nil, nil, definitionIssues(Identity{}, "/", err)
	}
	compiled, issues := service.compiler.compilePackageValue(migrated)
	return migrated, compiled, receipt, issues
}

// PreviewResult exposes the same typed conversion used by verification and
// forwarding, including provenance and diagnostics for the editor and Agent.
type PreviewResult struct {
	Effective *CompiledConversion `json:"effective,omitempty"`
	Output    Value               `json:"output,omitzero"`
	Semantic  Value               `json:"semantic,omitzero"`
	Issues    []ConversionIssue   `json:"issues"`
}

// PreviewInput selects a conversion or a complete declared workflow fixture.
// Both editor and Agent send this contract to the same authoring service.
type PreviewInput struct {
	ConversionPolicy  *ConversionPolicy `json:"conversionPolicy,omitempty"`
	ConversionContext ConversionContext `json:"conversionContext,omitempty"`
	ConversionPhase   ConversionPhase   `json:"conversionPhase,omitempty"`
	Definition        Value             `json:"definition"`
	Direction         Direction         `json:"direction,omitempty"`
	Input             Value             `json:"input,omitzero"`
	Sequence          bool              `json:"sequence,omitempty"`
	Mode              string            `json:"mode,omitempty"`
	Sample            string            `json:"sample,omitempty"`
	Operation         string            `json:"operation,omitempty"`
	Kind              string            `json:"kind,omitempty"`
	Purpose           string            `json:"purpose,omitempty"`
}

// PreviewWorkflow executes request/response/event mappings, a mixed session
// trace, or one task mapping without saving or enabling a protocol revision.
func (service *Service) PreviewWorkflow(ctx context.Context, input PreviewInput) PreviewResult {
	view := service.View()
	if input.Mode == "conversion" {
		sink := &DiagnosticSink{}
		route := input.ConversionContext
		route.ResponseWire = input.Direction == EncodeResponse || input.Direction == EncodeEvent
		conversion, route, err := view.resolvePreviewConversion(route, input.ConversionPhase, input.ConversionPolicy)
		// Authoring uses the same explicit synthetic execution as fixture previews.
		route = route.WithOperation(EvaluationContext{operation: &verificationOperation})
		var output Value
		if err == nil {
			if input.ConversionPhase == ConversionSourceEvent {
				source, exists := view.Pin(route.Source.DefinitionID)
				if !exists || source.Identity() != route.Source {
					err = operationMetadataError("/context", "preview source revision changed")
				} else {
					state := NewSourceEventState(conversion, route, source, sink)
					defer state.Release()
					output, err = state.Sequence(ctx, input.Input)
				}
			} else {
				output, err = view.previewConversionPhase(ctx, conversion, route, input, sink)
			}
		}
		issues := sink.Issues()
		if err != nil {
			var failure *ConversionError
			if errors.As(err, &failure) {
				issues = AppendDiagnostics(issues, failure.Issues...)
			} else {
				issues = AppendDiagnostics(issues, ConversionIssue{Code: ConversionRejected, Severity: SeverityError, Stage: "preview", Path: "/conversionPolicy", Reason: err.Error()})
			}
		}
		return PreviewResult{Output: output, Issues: issues, Effective: conversion}
	}

	if input.Mode == "" || input.Mode == "mapping" {
		if input.Direction == EncodeEvent {
			compiled, issues := service.compiler.compilePackageValue(input.Definition)
			if IssuesError(issues) != nil {
				return PreviewResult{Issues: issues}
			}
			route := input.ConversionContext
			if route.Source.DefinitionID != "" {
				source, exists := view.Pin(route.Source.DefinitionID)
				if !exists {
					return PreviewResult{Issues: []ConversionIssue{{Code: InvalidInput, Severity: SeverityError, Stage: "preview", Path: "/conversionContext/source", Reason: "preview source protocol is not active"}}}
				}
				route.Source = source.Identity()
			}
			route.Target = compiled.Identity()
			layers := []ConversionPolicy{{SchemaVersion: ConversionPolicySchemaVersion, ID: "mapping-preview", Rules: compiled.defaultConversionRules(ConversionEvent)}}
			if input.ConversionPolicy != nil {
				layers = append(layers, *input.ConversionPolicy)
			}
			conversion, err := ResolveConversionForPair(compiled, compiled, layers...)
			if err != nil {
				return PreviewResult{Issues: sampleIssues(compiled, Sample{}, "/conversionPolicy", err)}
			}
			options := (EvaluationContext{Scope: route.Scope, Diagnostics: &DiagnosticSink{}}).WithConversion(conversion, route)
			result := service.previewCompiled(ctx, compiled, input.Direction, input.Input, input.Sequence, options)
			result.Effective = conversion
			return result
		}
		return service.Preview(ctx, input.Definition.Bytes(), input.Direction, input.Input, input.Sequence, EvaluationContext{})
	}
	compiled, issues := service.compiler.compilePackageValue(input.Definition)
	if IssuesError(issues) != nil {
		return PreviewResult{Issues: issues}
	}
	var semantic any
	var output Value
	var err error
	switch input.Mode {
	case "agent":
		var preferences AgentPreferences
		err = decodeContract(input.Input.Bytes(), &preferences)
		if err == nil {

			semantic, err = compiled.prepareAgentSettings(ctx, preferences, nil)

		}
		if err == nil {
			output, err = EncodeValue(semantic)
		}
	case "count_tokens":
		var result verificationResult
		result, err = executeTokenCountSample(ctx, compiled, Sample{Operation: input.Operation, Direction: input.Direction, Input: input.Input, Scope: Scope{Model: input.ConversionContext.Model}})
		output, semantic = result.output, result.semantic
		if err == nil && input.Direction == DecodeRequest {
			output, err = EncodeValue(semantic)
		}
	case "models":
		if input.Direction == EncodeResponse {
			semantic = input.Input
			output, err = compiled.previewModelEncoding(ctx, input.Operation, input.Input)
			break
		}
		if input.Direction != "" && input.Direction != DecodeResponse {
			err = fmt.Errorf("models preview requires decode_response or encode_response")
			break
		}
		semantic, err = compiled.DecodeModelPage(ctx, input.Operation, input.Input)
		if err == nil {
			output, err = EncodeValue(semantic)
		}
	case "task":
		output, err = executeTaskSample(ctx, compiled, TaskSample{ID: "preview", Operation: input.Operation, Kind: input.Kind, Purpose: input.Purpose, Input: input.Input})
		semantic = input.Input
	case "session":
		var sample *SessionSample
		for _, entry := range compiled.verificationSessionSamples() {
			if entry.ID == input.Sample {
				sample = &entry
				break
			}
		}
		if sample == nil {
			err = fmt.Errorf("session preview requires an existing sample")
			break
		}
		var evidence sessionEvidence
		evidence, err = executeSessionSample(ctx, compiled, *sample)
		semantic = evidence.events
		if err == nil {
			output, err = EncodeValue(evidence.checks)
		}
	default:
		err = fmt.Errorf("unknown preview mode")
	}
	if err != nil {
		return PreviewResult{Issues: sampleIssues(compiled, Sample{ID: input.Sample}, "/preview", err)}
	}
	value, err := EncodeValue(semantic)
	if err != nil {
		return PreviewResult{Issues: sampleIssues(compiled, Sample{}, "/preview", err)}
	}
	return PreviewResult{Output: output, Semantic: value, Issues: []ConversionIssue{}}
}

func (view RegistryView) previewConversionPhase(ctx context.Context, conversion *CompiledConversion, route ConversionContext, input PreviewInput, sink *DiagnosticSink) (Value, error) {
	options := EvaluationContext{Scope: route.Scope, operation: route.operation}
	switch input.ConversionPhase {
	case ConversionIngress, ConversionRequest, ConversionEvent:
		return conversion.ProjectSemanticValue(ctx, input.ConversionPhase, input.Input, route, sink)
	case ConversionResponse:
		if !conversion.HasContinuationRecovery(ConversionResponse, route) {
			return conversion.ProjectSemanticValue(ctx, ConversionResponse, input.Input, route, sink)
		}
		var response Response
		if err := input.Input.Decode(&response); err != nil {
			return Value{}, err
		}
		target, exists := view.Pin(route.Target.DefinitionID)
		if !exists || target.Identity() != route.Target {
			return Value{}, operationMetadataError("/context", "preview target revision changed")
		}
		route, err := prepareContinuationEvidence(ctx, conversion, target, ConversionResponse, response.Content, route)
		if err != nil {
			return Value{}, err
		}
		if route.continuation != nil {
			defer route.continuation.Release()
		}
		output, err := conversion.ProjectSemanticValue(ctx, ConversionResponse, input.Input, route, sink)
		if err != nil {
			return Value{}, err
		}
		if route.continuation != nil {
			response = Response{}
			if err := output.Decode(&response); err != nil {
				return Value{}, err
			}
			route.ResponseWire = true
			options = options.WithContinuation(route.continuation).WithDocumentInstructions()
			before, err := target.EncodeResponseValue(ctx, &response, options)
			if err != nil {
				return Value{}, err
			}
			wire, err := conversion.TransformWire(ctx, before, route, sink)
			if err != nil {
				return Value{}, err
			}
			wire, err = target.EncodeContinuationResponse(ctx, wire, options)
			if err != nil {
				return Value{}, err
			}
			if err := target.ValidateResponseOutput(ctx, before, wire, options); err != nil {
				return Value{}, err
			}
			if err := route.continuation.CommitDelivery(); err != nil {
				return Value{}, err
			}
		}
		return output, nil
	case ConversionWire:
		if input.Direction == EncodeEvent {
			return view.previewWireEvents(ctx, conversion, route, input.Input, input.Sequence, sink)
		}
		output, err := conversion.TransformWire(ctx, input.Input, route, sink)
		if err != nil {
			return Value{}, err
		}
		if input.Direction == EncodeResponse || input.Direction == EncodeRequest {
			target, exists := view.Pin(route.Target.DefinitionID)
			if !exists || target.Identity() != route.Target {
				return Value{}, operationMetadataError("/context", "preview target revision changed")
			}
			if input.Direction == EncodeResponse {
				err = target.ValidateResponseOutput(ctx, input.Input, output, options)
			} else {
				err = target.ValidateRequestOutput(ctx, output, options)
			}
			if err != nil {
				return Value{}, err
			}
		}
		return output, nil
	default:
		return Value{}, ErrDirectPhaseEvaluationUnsupported
	}
}

// Preview validates an unsaved definition and executes its typed adapter.
func (service *Service) Preview(ctx context.Context, raw []byte, direction Direction, input Value, isSequence bool, options EvaluationContext) PreviewResult {
	compiled, issues := service.compiler.Compile(raw)
	if IssuesError(issues) != nil {
		return PreviewResult{Issues: issues}
	}
	return service.previewCompiled(ctx, compiled, direction, input, isSequence, options)
}

func (service *Service) previewCompiled(ctx context.Context, compiled *Compiled, direction Direction, input Value, isSequence bool, options EvaluationContext) PreviewResult {
	sample := Sample{ID: "preview", Direction: direction, Input: input, Sequence: isSequence, Context: options.Values, Scope: options.Scope}
	var result verificationResult
	var err error
	if isEventDirection(direction) {
		options.State, options.operation = NewEvaluationState(), &verificationOperation
		defer options.State.Release()
		result, err = executeEventFixtureWithState(ctx, compiled, sample, options)
	} else {
		result, err = executeVerificationSample(ctx, compiled, sample)
	}
	if err != nil {
		return PreviewResult{Issues: AppendDiagnostics(options.Diagnostics.Issues(), sampleIssues(compiled, sample, "/preview", err)...)}
	}
	if direction == EncodeResponse {
		err = compiled.ValidateResponseOutput(ctx, result.output, result.output, options)
	}
	// Package sequence fixtures already checked each final batch and delivery.
	if direction == EncodeEvent && !isSequence {
		var frames []Value
		if result.output.Decode(&frames) == nil {
			for _, frame := range frames {
				err = compiled.ValidateWireOutputContext(ctx, direction, frame)
				if err != nil {
					break
				}
			}
		} else {
			err = compiled.ValidateWireOutputContext(ctx, direction, result.output)
		}
	}
	if err != nil {
		return PreviewResult{Issues: sampleIssues(compiled, sample, "/preview", err)}
	}
	semantic, err := EncodeValue(result.semantic)
	if err != nil {
		return PreviewResult{Issues: sampleIssues(compiled, sample, "/preview", err)}
	}
	output := result.output
	if direction == DecodeRequest || direction == DecodeResponse || isEventDecoder(direction) {
		output = semantic
	}
	return PreviewResult{Output: output, Semantic: semantic, Issues: AppendDiagnostics([]ConversionIssue{}, options.Diagnostics.Issues()...)}
}

// VerifyRevision refreshes offline evidence for an immutable rollback candidate
// using the currently installed compiler, without changing the author's draft.
func (service *Service) VerifyRevision(ctx context.Context, id, hash string) (VerificationReport, error) {
	revision, err := service.repository.ReadProtocolRevision(ctx, id, hash)
	if err != nil {
		return VerificationReport{}, err
	}
	compiled, issues := service.compiler.compilePackageValue(revision.Definition)
	if err := IssuesError(issues); err != nil {
		return VerificationReport{}, err
	}
	if compiled.hash != hash || compiled.identity.DefinitionID != id {
		return VerificationReport{}, fmt.Errorf("stored revision identity/hash mismatch")
	}
	report := Verify(ctx, compiled)
	if err := ctx.Err(); err != nil {
		return VerificationReport{}, err
	}
	if err := service.repository.SaveProtocolReport(ctx, id, hash, report); err != nil {
		return VerificationReport{}, err
	}
	return report, nil
}

// ReadRevision exposes the selected immutable definition.
func (service *Service) ReadRevision(ctx context.Context, id, hash string) (Revision, error) {
	return service.repository.ReadProtocolRevision(ctx, id, hash)
}

// LoadRevision restores a pinned durable operation without consulting today's
// active pointer. Current-engine evidence is still required after an upgrade.
func (service *Service) LoadRevision(ctx context.Context, id, hash string) (*Compiled, error) {
	if active, exists := service.Pin(id); exists && active.Hash() == hash {
		return active, nil
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	// Retention keeps the process cache's weak graph live, not authorization.
	// Always reread durable bytes/evidence and run CanActivate, even on a hit.
	key := id + "/" + hash
	compiled, err := service.loadVerifiedRevision(ctx, id, hash)
	if err != nil {
		service.dropRetained(key)
		return nil, err
	}
	service.retainRevision(key, compiled)
	return compiled, nil
}

// These helpers require service.mu. Hits never refresh FIFO order. The byte
// budget counts definition bytes, as before; it is not a graph-heap estimate.
func (service *Service) retainRevision(key string, compiled *Compiled) {
	if service.retained[key] == compiled {
		return
	}
	service.dropRetained(key)
	size := compiled.definition.Len()
	limits := service.compiler.limits
	if size > limits.BufferBytes || limits.StateItems <= 0 {
		return
	}
	for len(service.retainedOrder) > 0 && (service.retainedBytes+size > limits.BufferBytes || len(service.retained) >= limits.StateItems) {
		service.dropRetained(service.retainedOrder[0])
	}
	if service.retained == nil {
		service.retained = map[string]*Compiled{}
	}
	service.retained[key] = compiled
	service.retainedOrder = append(service.retainedOrder, key)
	service.retainedBytes += size
}

func (service *Service) dropRetained(key string) {
	compiled := service.retained[key]
	if compiled == nil {
		return
	}
	service.retainedBytes -= compiled.definition.Len()
	delete(service.retained, key)
	for index, entry := range service.retainedOrder {
		if entry == key {
			copy(service.retainedOrder[index:], service.retainedOrder[index+1:])
			service.retainedOrder[len(service.retainedOrder)-1] = ""
			service.retainedOrder = service.retainedOrder[:len(service.retainedOrder)-1]
			break
		}
	}
}

// ReadReport returns current-engine offline evidence for the selected revision.
func (service *Service) ReadReport(ctx context.Context, id, hash string) (VerificationReport, error) {
	return service.repository.ReadProtocolReport(ctx, id, hash)
}

// Activations returns persisted revision pointers for management views.
func (service *Service) Activations(ctx context.Context) ([]Activation, error) {
	return service.repository.ListProtocolActivations(ctx)
}

// RevisionChange describes one field replacement without mutating either side.
type RevisionChange struct {
	Path   string `json:"path"`
	Before Value  `json:"before,omitzero"`
	After  Value  `json:"after,omitzero"`
}

// Diff compares immutable revisions. Arrays are shown as explicit replacements
// so a review never mistakes reorder/deletion for independent object edits.
func (service *Service) Diff(ctx context.Context, id, beforeHash, afterHash string) ([]RevisionChange, error) {
	before, err := service.repository.ReadProtocolRevision(ctx, id, beforeHash)
	if err != nil {
		return nil, err
	}
	after, err := service.repository.ReadProtocolRevision(ctx, id, afterHash)
	if err != nil {
		return nil, err
	}
	changes := []RevisionChange{}
	var visit func(string, Value, Value)
	visit = func(path string, left, right Value) {
		if equalValues(left, right) {
			return
		}
		if left.IsObject() && right.IsObject() {
			first, _ := left.ReadObject()
			second, _ := right.ReadObject()
			keys := map[string]bool{}
			for key := range first {
				keys[key] = true
			}
			for key := range second {
				keys[key] = true
			}
			for _, key := range sortedKeys(keys) {
				visit(path+"/"+escapePointer(key), first[key], second[key])
			}
			return
		}
		changes = append(changes, RevisionChange{Path: path, Before: left, After: right})
	}
	visit("", before.Definition, after.Definition)
	return changes, nil
}

// --- authoring_identity.go ---

func ProtocolIdentityFields(document Object) (Object, string, error) {
	var version int
	if document["schemaVersion"].Decode(&version) == nil && (version == 3 || version == legacyPackageSchemaVersion || version == ProtocolPackageSchemaVersion) {
		fields, err := document["spec"].ReadObject()
		return fields, "/spec", err
	}
	return document, "", nil
}

// --- authoring_wire_events.go ---

func (view RegistryView) previewWireEvents(ctx context.Context, conversion *CompiledConversion, route ConversionContext, input Value, sequence bool, sink *DiagnosticSink) (Value, error) {
	if !sequence {
		return Value{}, streamIssue(InvalidInput, "/sequence", "final wire event preview requires sequence: true")
	}
	target, exists := view.Pin(route.Target.DefinitionID)
	if !exists || target.Identity() != route.Target {
		return Value{}, operationMetadataError("/context", "preview target revision changed")
	}
	validation, err := target.NewWireStreamValidation(route.Scope)
	if err != nil {
		return Value{}, err
	}
	defer validation.Release()
	var frames []Value
	if err := input.Decode(&frames); err != nil {
		return Value{}, streamIssue(InvalidInput, "/input", "wire event preview requires a frame array")
	}
	options := EvaluationContext{Scope: route.Scope, operation: route.operation}
	for index, frame := range frames {
		output, err := conversion.TransformWire(ctx, frame, route, sink)
		if err != nil {
			return Value{}, err
		}
		if err := validation.ConsumeTransformed(ctx, frame, output, options); err != nil {
			return Value{}, err
		}

		if err := validation.CommitDelivery(); err != nil {
			return Value{}, err
		}
		frames[index] = output
	}
	if err := validation.Finish(); err != nil {
		return Value{}, err
	}
	return EncodeValue(frames)
}

// --- catalog.go ---

type OperationInfo struct {
	Name        string   `json:"name"`
	Fields      []string `json:"fields"`
	Required    []string `json:"required,omitempty"`
	Result      JSONType `json:"result"`
	Description string   `json:"description"`
}

var expressionOperations = []OperationInfo{
	{"read", []string{"from", "name", "path", "required"}, nil, AnyType, "Read an RFC 6901 pointer; preserve missing and null. Optional reads also accept $input/path, $root/path, $item/path, $context/path, $runtime/path, $state/slot/path or $binding/escaped-name/path as a JSON string. Existing scope permissions apply. Native replay predicates can read runtime /encoding/hasRendered, a prior encoding fact, not a delivery proof."},
	{"let", []string{"name", "source", "body"}, []string{"name", "source", "body"}, AnyType, "Evaluate source once and bind its immutable value by name within body; nested bindings may shadow outer names."},
	{"with_input", []string{"source", "body"}, []string{"source", "body"}, AnyType, "Evaluate body with the selected immutable input without encoding it; root remains the original document, and only original reads retain wire provenance."},
	{"track_tool", []string{"name", "source", "body"}, []string{"name", "source", "body"}, StringType, "Stage bounded JSON/text tool arguments with explicit snapshot, done and emit flags; emit returns every previously withheld byte once."},
	{"track_text", []string{"name", "source", "body", "policy"}, []string{"name", "source", "body", "policy"}, StringType, "Stage a text delta or append-only snapshot for a stable item key and fixed channel, returning only its new suffix."},
	{"track_array", []string{"name", "source", "body", "policy"}, []string{"name", "source", "body", "policy"}, ArrayType, "Track array deltas or snapshots by semantic digest and member count, returning only new members without retaining the forwarded prefix."},
	{"require_disposition", []string{"name", "source"}, []string{"name", "source"}, BooleanType, "Request a declared loss disposition in the target event transaction; source supplies the actual diagnostic path. Authorization precedes encoding and state commit."},
	{"track_position", []string{"name", "source", "body"}, []string{"name", "source", "body"}, IntegerType, "Append a nonnegative length for an item to a fixed output channel; retain coalesced position intervals and return the channel end."},
	{"project_range", []string{"name", "source", "body"}, []string{"name", "source", "body"}, ObjectType, "Project an item's declared start/end range into a tracked output channel; reject ranges crossing other items' output."},
	{"json_digest", []string{"source"}, []string{"source"}, StringType, "Hash a present JSON value by exact semantic content without encoding it. Missing stays missing; null, member types and exact numbers remain distinct."},
	{"buffer_text", []string{"name", "source", "body", "operation"}, []string{"name", "source", "operation"}, StringType, "Retain bounded text by item and fixed channel. Append/snapshot return the suffix; read materializes an immutable whole, length reads byte count, release discards it."},
	{"buffer_array", []string{"name", "source", "body", "operation"}, []string{"name", "source", "operation"}, ArrayType, "Retain a bounded array by item and fixed channel. Append/snapshot return added members; read shares an immutable array, length reads member count, release discards it."},
	{"read_delivered_item", []string{"namespace", "source"}, []string{"namespace", "source"}, ObjectType, "Read entity, payload type and completion for a delivered item in a fixed wire namespace; unsent or rejected state is never readable."},
	{"resume_text", []string{"namespace", "name", "source", "body"}, []string{"namespace", "name", "source", "body"}, AnyType, "Initialize a text tracker from an open delivered entity in a fixed namespace, cloning its digest and byte count; success yields missing."},
	{"resume_tool", []string{"namespace", "name", "source", "body"}, []string{"namespace", "name", "source", "body"}, AnyType, "Initialize a JSON argument tracker from an open delivered entity, owning its prefix once and marking it as sent; explicit placeholders remain replaceable by real input."},
	{"pointer_join", []string{"source", "items"}, []string{"source", "items"}, StringType, "Append decoded string segments to an RFC 6901 pointer, escaping each segment without reading or writing the selected document."},
	{"resolve_item", []string{"source"}, []string{"source"}, ObjectType, "Resolve item/call/index aliases and an existing parent within the current stream transaction."},
	{"index_values", []string{"name"}, []string{"name"}, ArrayType, "Read current values of a declared persistent index; enumerate explicitly, then sort by the authored numeric position when order matters."},
	{"with_index", []string{"name", "keyMode", "policy", "body"}, []string{"name", "keyMode", "policy", "body"}, AnyType, "Create a lexical raw_json index with last, first or reject duplicate policy; its bounded state lasts only through body."},
	{"remember", []string{"name", "source", "body"}, []string{"name", "source", "body"}, AnyType, "Evaluate a raw JSON key from source and a value from body, record the value, and return this evaluated value without materializing containers."},
	{"recall", []string{"name", "source", "policy"}, []string{"name", "source", "policy"}, AnyType, "Read a lexical index by raw JSON key; explicitly omit or reject a missing key."},
	{"forget", []string{"name", "source"}, []string{"name", "source"}, BooleanType, "Remove a raw JSON key from a lexical index, releasing its logical entry and byte budget; return whether it was present."},
	{"index_size", []string{"name"}, []string{"name"}, IntegerType, "Read the number of live entries in a lexical or declared persistent index, including this transaction's writes, without enumerating values."},
	{"index", nil, nil, IntegerType, "Read the zero-based position in the immediate iteration source array, not an original wire location."},
	{"literal", []string{"value"}, []string{"value"}, AnyType, "Return declared JSON without number coercion."},
	{"omit", nil, nil, AnyType, "Explicitly omit an object field or array-map result."},
	{"reject", []string{"path", "source", "reason", "diagnostic", "scope", "region"}, []string{"reason", "diagnostic"}, AnyType, "Stop the selected branch with a static classification and reason. Optional node scope requires region core and a proven enclosing Core2 node traversal. Choose one diagnostic location: a literal path or a string pointer read from source."},
	{"object", []string{"fields"}, nil, ObjectType, "Construct an object; omit only missing expression values."},
	{"check_fields", []string{"source", "keys", "prefixes", "policy", "onUnknown"}, []string{"source", "keys", "policy", "onUnknown"}, ObjectType, "Keep an object unchanged after checking its declared member names and prefixes; reject the first unknown member or its first object leaf using a static diagnostic base."},
	{"array", []string{"items"}, nil, ArrayType, "Construct an ordered array."},
	{"length", []string{"source"}, []string{"source"}, IntegerType, "Count array members without encoding them; missing, null and non-array values are errors."},
	{"utf16_length", []string{"source"}, []string{"source"}, IntegerType, "Count UTF-16 code units in a string without constructing a character array."},
	{"map", []string{"source", "body"}, []string{"source", "body"}, ArrayType, "Map each array element in original order."},
	{"walk", []string{"source", "body", "region"}, []string{"source", "body", "region"}, ArrayType, "Traverse a fixed wire, Core2, or schema region with a statically descending body."},
	{"visit", []string{"source", "body", "region", "domain"}, []string{"source", "body", "region", "domain"}, AnyType, "Visit one selected wire, Core2 node, or computed value with domain item. Bind it once without an array index; only a proven wire or Core2 region may recurse."},
	{"recur", []string{"source", "region"}, []string{"source", "region"}, ArrayType, "Re-enter the nearest traversal on a proven child edge in the same region."},
	{"capture_native", []string{"source", "region"}, []string{"source", "region"}, ObjectType, "Capture an original wire range with its owning revision, direction, and scope; omitted when native preservation is disabled."},
	{"capture_source", []string{"source", "region"}, []string{"source", "region"}, ObjectType, "Capture a location in the original wire region without retaining its contents."},
	{"is_carrier", []string{"source"}, []string{"source"}, BooleanType, "Test whether an original wire location was selected as a gateway continuation carrier; source request programs only."},
	{"replay_native", []string{"source"}, []string{"source"}, AnyType, "Replay a Native value against the bound target, scope and native budget; package encode programs only."},
	{"native_matches", []string{"source", "path", "operation", "name"}, []string{"source", "operation"}, BooleanType, "Classify native provenance as an array_item or named array_item_field below a declared parent pointer and a compatible target wire; this does not authorize replay or check resource scope."},
	{"flatmap", []string{"source", "body"}, []string{"source", "body"}, ArrayType, "Map each element to an array and flatten one level."},
	{"filter", []string{"source", "when"}, []string{"source", "when"}, ArrayType, "Select elements with a strictly boolean predicate."},
	{"group_runs", []string{"source", "when"}, []string{"source", "when"}, ArrayType, "Partition an array into consecutive runs with the same boolean predicate result; retain every original member in order without merging separated runs."},
	{"choose", []string{"source", "cases", "otherwise"}, []string{"source", "cases"}, AnyType, "Select a required branch by string discriminator; no implicit fallback."},
	{"if", []string{"when", "then", "otherwise"}, []string{"when", "then"}, AnyType, "Conditionally emit a value; false without otherwise means omission."},
	{"enum", []string{"source", "values", "otherwise"}, []string{"source", "values"}, AnyType, "Map a string through declared literal values; evaluate otherwise only for an unmapped string, or reject when it is absent."},
	{"cast", []string{"source", "to"}, []string{"source", "to"}, AnyType, "Perform a lossless scalar conversion; never truncate numbers."},
	{"merge", []string{"items", "policy"}, []string{"items", "policy"}, ObjectType, "Explicitly merge objects with reject, first or last collision policy."},
	{"merge_deep", []string{"items", "onConflict"}, []string{"items"}, ObjectType, "Recursively union objects; overlapping non-object values always conflict, even when equal. Optional onConflict classifies only this merge's leaf collisions. Arrays are atomic. Missing, null and non-object operands fail."},
	{"check_usage", []string{"source"}, []string{"source"}, AnyType, "Check existing core Usage arithmetic and retain its diagnostics; return the original immutable value without normalizing, encoding or emitting an event."},
	{"check_links", []string{"source", "policy", "required"}, []string{"source", "policy"}, BooleanType, "Check ordered define/resolve/barrier records with key, optional group and diagnostic path. key policy requires explicit keys; unique_group resolves an absent key only through one pending group member; fifo_group resolves an absent key through the oldest pending group member. required demands no unresolved definitions at completion."},
	{"merge_usage", []string{"items"}, []string{"items"}, ObjectType, "Merge core Usage snapshots in order, preserving observed counters and recomputing inferred totals; missing or null snapshots are absent, and an entirely absent result is omitted."},
	{"project", []string{"source", "keys", "policy"}, []string{"source", "keys", "policy"}, ObjectType, "Include or exclude declared object keys; retain present null values and never create missing fields."},
	{"keys", []string{"source"}, []string{"source"}, ArrayType, "Return an object's sorted, unique decoded key strings after JSON key normalization, without materializing member values or granting native provenance. Missing, null and non-object sources are errors."},
	{"entries", []string{"source", "policy"}, []string{"source"}, ArrayType, "Read key/value members. Omitted policy sorts and folds decoded duplicate keys; preserve retains original member order and duplicates for explicit validation."},
	{"from_entries", []string{"source", "policy", "onConflict"}, []string{"source", "policy"}, ObjectType, "Construct an object from key/value entries. Explicitly reject duplicate keys, require byte-identical values, or select the last value. No implicit empty value."},
	{"concat", []string{"items"}, []string{"items"}, ArrayType, "Concatenate ordered arrays."},
	{"join", []string{"items", "source"}, nil, StringType, "Concatenate either string expressions in items or a source array of strings, without implicit coercion."},
	{"sort", []string{"source", "key"}, []string{"source", "key"}, ArrayType, "Stable sort by a declared scalar JSON pointer."},
	{"associate", []string{"source", "key"}, []string{"source", "key"}, ObjectType, "Index items by a unique string identity; duplicate identities fail."},
	{"exists", []string{"source"}, []string{"source"}, BooleanType, "Test presence, including explicit null, false and zero."},
	{"present", []string{"source"}, []string{"source"}, BooleanType, "Test presence with a non-null value; explicit null counts as absent."},
	{"type", []string{"source"}, []string{"source"}, StringType, "Read the JSON kind as missing, null, string, array, object, boolean or number without decoding its contents."},
	{"is_integer", []string{"source"}, []string{"source"}, BooleanType, "Test whether a present non-null JSON number decodes as int64, without coercion or truncation."},
	{"is_integral", []string{"source"}, []string{"source"}, BooleanType, "Test whether a JSON number is mathematically integral, including decimal and exponent forms beyond int64; non-numbers return false."},
	{"integer", []string{"operation", "items"}, []string{"operation", "items"}, AnyType, "Checked int64 add (at least two operands), subtract, multiply, divide, remainder, lt, lte, gt or gte (two operands); evaluate all operands before numeric validation. Division truncates toward zero; zero divisors and overflow fail."},
	{"equal", []string{"items"}, []string{"items"}, BooleanType, "Compare two JSON values semantically with exact numbers."},
	{"equal_text", []string{"items"}, []string{"items"}, BooleanType, "Compare two text operands, each a string or an array of strings, without concatenating them. Evaluate both operands before validating their text; missing, null and non-string members fail."},
	{"all", []string{"items"}, []string{"items"}, BooleanType, "Boolean conjunction, with no truthiness coercion."},
	{"any", []string{"items"}, []string{"items"}, BooleanType, "Boolean disjunction, with no truthiness coercion."},
	{"not", []string{"source"}, []string{"source"}, BooleanType, "Invert a boolean."},
	{"parse_json", []string{"source"}, []string{"source"}, AnyType, "Decode a JSON string; invalid or absent tool arguments fail."},
	{"stringify_json", []string{"source"}, []string{"source"}, StringType, "Encode a present JSON value as a string."},
	{"split_data_uri", []string{"source"}, []string{"source"}, ObjectType, "Split an exact data URI base64 marker into kind, MIME and opaque data without decoding or validating the payload."},
	{"strip_prefix", []string{"source", "value"}, []string{"source", "value"}, StringType, "Remove a required literal string prefix; a mismatching input is an error."},
	{"trim_prefix", []string{"source", "value"}, []string{"source", "value"}, StringType, "Remove a literal string prefix when present; a mismatching input passes through unchanged."},
	{"lower", []string{"source"}, []string{"source"}, StringType, "Convert a string to Unicode lower case without coercing other JSON values."},
	{"has_control", []string{"source"}, []string{"source"}, BooleanType, "Report whether a string contains a Unicode control character (category Cc)."},
	{"quote_string", []string{"source"}, []string{"source"}, StringType, "Quote a string as a Go string literal for exact diagnostic text; do not apply JSON HTML escaping."},
	{"has_prefix", []string{"source", "value"}, []string{"source", "value"}, BooleanType, "Test whether a string begins with a declared literal string; matching is case sensitive."},
	{"contains", []string{"source", "value"}, []string{"source", "value"}, BooleanType, "Test whether a string contains a declared literal string; matching is case sensitive."},
	{"matches_charset", []string{"source", "value"}, []string{"source", "value"}, BooleanType, "Test whether every decoded Unicode codepoint belongs to a literal string alphabet; matching is case sensitive without normalization. Empty input matches every alphabet; an empty alphabet matches only empty input."},
	{"ref", []string{"ref"}, []string{"ref"}, AnyType, "Invoke a named program compiled once for its static scope; recursive references fail, and execution values remain local to each invocation."},
}

// ExpressionCatalog returns an independent copy of mapping operation metadata.
func ExpressionCatalog() []OperationInfo {
	result := make([]OperationInfo, len(expressionOperations))
	for index, operation := range expressionOperations {
		result[index] = operation
		result[index].Fields = append([]string(nil), operation.Fields...)
		result[index].Required = append([]string(nil), operation.Required...)
	}
	return result
}

// CapabilityCatalog lists every semantic feature recognized by this engine.
func CapabilityCatalog() []Capability {
	return []Capability{TextCapability, OutputConstraintsCapability, FunctionToolsCapability, FreeTextToolsCapability, ServerToolsCapability, NativeExtensionsCapability, ControlStateCapability, ImagesCapability, AudioCapability, VideoCapability, DocumentsCapability, ReasoningCapability, ReasoningHistoryRetentionCapability, SignaturesCapability, EncryptedReasoningCapability, CacheBreakpointsCapability, CacheKeysCapability, CacheRetentionCapability, CacheResourcesCapability, CacheOptionsCapability, CachePrewarmCapability, SessionsCapability, RealtimeMediaCapability, AsyncJobsCapability, UsageCapability}
}

// DirectionCatalog lists independently implementable adapter operations.
func DirectionCatalog() []Direction {
	return []Direction{DecodeRequest, EncodeRequest, DecodeResponse, EncodeResponse, DecodeEvent, EncodeEvent, DecodeClientEvent, EncodeUpstreamEvent}
}

// TransportCatalog describes installed wire framing vocabulary.
func TransportCatalog() []Transport { return []Transport{HTTPJSON, SSE, NDJSON, WebSocket} }

// OperationKindCatalog describes declarative gateway operations.
func OperationKindCatalog() []string {
	return []string{"generate", "session", "submit", "status", "result", "cancel", "models", "count_tokens"}
}

// EventCatalog lists the supported semantic event vocabulary.
func EventCatalog() []EventType {
	return []EventType{SessionStarted, SessionConfigured, ResponseStarted, ItemStarted, ItemDelta, ItemSnapshot, ItemFinished, UsageUpdated, MetadataUpdated, ResponseFinished, OperationFailed, OperationCancelled, MediaReceived, NativeEvent, SessionConfigure, InputAppend, InputCommit, ResponseCreate, ResponseCancel, ToolResultSubmitted, SessionClose}
}

// DiagnosticCatalog lists stable machine-readable compiler/runtime codes.
func DiagnosticCatalog() []IssueCode {
	return []IssueCode{InvalidDefinition, InvalidInput, UnsupportedCapability, UnsupportedNative, ResourceScopeMismatch, InvalidAssociation, InvalidMutation, LimitExceeded, VerificationRequired, VerificationMismatch, IncompleteCoverage, UpstreamContractViolation, ConversionNormalized, ConversionDegraded, ConversionRejected, ContinuationUnavailable, TaskOperationFailed, TaskSubmissionUncertain, ExecutionCancelled, ExecutionTimeout}
}

// --- compiled_catalog.go ---

func (compiled *Compiled) DeclaredCapabilities() CapabilitySet {
	return maps.Clone(compiled.capabilities)
}

// --- registry.go ---

type registrySnapshot struct {
	entries  map[string]*Compiled
	failures map[string]string
	sequence uint64
}

var registryPublicationSequence atomic.Uint64

func newRegistrySnapshot(entries map[string]*Compiled, failures map[string]string) *registrySnapshot {
	return &registrySnapshot{entries: entries, failures: failures, sequence: registryPublicationSequence.Add(1)}
}

func (service *Service) publishSnapshot(entries map[string]*Compiled, failures map[string]string) {
	service.snapshot.Store(newRegistrySnapshot(entries, failures))
}

func (view RegistryView) CheckDocumentRevision(ctx context.Context, compiled *Compiled, direction Direction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var identity Identity
	if compiled != nil {
		identity = compiled.identity
		if view.snapshot != nil {
			active := view.snapshot.entries[identity.DefinitionID]
			if active == compiled || compiled == view.verificationPeer {
				return nil
			}
			if active != nil && active.packagePlan != nil {
				for _, counter := range active.packagePlan.tokenCounts {
					if counter.request == compiled {
						return nil
					}
				}
			}
		}
	}
	return IssuesError([]ConversionIssue{{Code: VerificationMismatch, Severity: SeverityError, Protocol: identity, Direction: direction, Stage: "routing", Path: "/revision", Reason: "document revision does not belong to the pinned registry snapshot"}})
}

// Service is shared by the editor, Agent and gateway. Administrative mutations
// are serialized; request reads pin a compiled pointer without locking or SQL.
type Service struct {
	compiler      *Compiler
	repository    Repository
	mu            sync.Mutex
	snapshot      atomic.Pointer[registrySnapshot]
	retained      map[string]*Compiled
	retainedOrder []string
	retainedBytes int
}

// NewService creates an empty registry. Reload validates persisted activations
// before they can serve requests; callers can still repair drafts on failure.
func NewService(compiler *Compiler, repository Repository) (*Service, error) {
	if compiler == nil || repository == nil {
		return nil, fmt.Errorf("protocol compiler and repository are required")
	}
	service := &Service{compiler: compiler, repository: repository}
	service.snapshot.Store(newRegistrySnapshot(map[string]*Compiled{}, nil))
	return service, nil
}

// Pin returns the immutable active revision for the duration of a request.
func (service *Service) Pin(id string) (*Compiled, bool) {
	compiled, exists := service.snapshot.Load().entries[id]
	return compiled, exists
}

// RegistryView pins all active definitions at one instant. In-flight routing
// can inspect multiple candidates without mixing snapshots during hot reload.
type RegistryView struct {
	snapshot         *registrySnapshot
	verificationPeer *Compiled
}

func (view RegistryView) PublicationSequence() uint64 {
	if view.snapshot == nil {
		return 0
	}
	return view.snapshot.sequence
}

// View obtains an immutable registry view without copying compiled definitions.
func (service *Service) View() RegistryView { return RegistryView{snapshot: service.snapshot.Load()} }

// Pin returns one definition from the captured view.
func (view RegistryView) Pin(id string) (*Compiled, bool) {
	compiled, exists := view.snapshot.entries[id]
	return compiled, exists
}

// IDs lists the captured revisions in deterministic order for binding checks.
func (view RegistryView) IDs() []string { return sortedKeys(view.snapshot.entries) }

// Failures describes isolated active revisions without changing activation intent.
func (view RegistryView) Failures() map[string]string {
	result := map[string]string{}
	for id, reason := range view.snapshot.failures {
		result[id] = reason
	}
	return result
}

// Schema exposes the installed compiler contract used by every authoring path.
func (service *Service) Schema() SchemaCatalog { return service.compiler.Schema() }

// Validate compiles an unsaved definition without changing drafts or activation.
func (service *Service) Validate(raw []byte) (*Compiled, []ConversionIssue) {
	key := service.compiler.compilationKey(raw)
	compiled, issues := service.compiler.compilePackageWithKey(raw, key)
	if compiled != nil && IsPresetProtocolID(compiled.identity.DefinitionID) {
		processCompilations.admitPreset(compiled.identity.DefinitionID, key, compiled)
	}
	return compiled, issues
}

// SaveDraft saves bounded JSON even if compilation fails, allowing incomplete
// authoring. It never changes the active revision or manufactures verification.
func (service *Service) SaveDraft(ctx context.Context, id string, raw []byte, expectedHash string) (Draft, []ConversionIssue, error) {
	if !definitionIdentifier.MatchString(id) {
		return Draft{}, nil, draftInputError("/id", fmt.Errorf("invalid protocol ID"))
	}
	if IsPresetProtocolID(id) {
		return Draft{}, nil, draftInputError("/id", fmt.Errorf("preset protocol %q is read-only and refreshes with the engine; copy it under a new ID to customize", id))
	}
	value, err := ParseValue(raw)
	if err != nil {
		return Draft{}, nil, draftInputError("/", err)
	}
	if err := checkValueLimits(value, definitionLimits(service.compiler.limits)); err != nil {
		return Draft{}, nil, draftInputError("/", err)
	}
	object, err := value.ReadObject()
	if err != nil {
		return Draft{}, nil, draftInputError("/", err)
	}
	identity, identityPath, err := ProtocolIdentityFields(object)
	if err != nil {
		return Draft{}, nil, draftInputError(identityPath, err)
	}
	var documentID string
	if err := identity["id"].Decode(&documentID); err != nil || documentID != id {
		return Draft{}, nil, draftInputError(identityPath+"/id", fmt.Errorf("definition ID must match draft ID"))
	}
	migrated, receipt, err := service.compiler.MigratePackage(value)
	if err != nil {
		return Draft{}, nil, err
	}
	draft, err := makeProtocolDraft(id, migrated)
	if err != nil {
		return Draft{}, nil, err
	}
	if receipt != nil {
		draft.Migration, draft.LegacyDefinition = receipt, value
	}
	draft, err = service.repository.SaveProtocolDraft(ctx, draft, expectedHash)
	if err != nil {
		return Draft{}, nil, err
	}
	_, issues := service.compiler.compilePackageValue(draft.Definition)
	return draft, issues, nil
}

func makeProtocolDraft(id string, value Value) (Draft, error) {
	fields, err := value.ReadObject()
	if err != nil {
		return Draft{}, err
	}
	canonical, err := EncodeValue(fields)
	if err != nil {
		return Draft{}, err
	}
	return Draft{ProtocolID: id, Hash: hashValue(canonical), Definition: value, UpdatedAt: time.Now().UTC()}, nil
}

func draftInputError(path string, err error) error {
	return IssuesError([]ConversionIssue{{Code: InvalidInput, Severity: SeverityError, Stage: "draft", Path: path, Reason: err.Error(), Suggestion: "Correct the draft JSON and retry with its current hash."}})
}

// ReadDraft returns editable content independently of the active pointer.
func (service *Service) ReadDraft(ctx context.Context, id string) (Draft, error) {
	return service.repository.ReadProtocolDraft(ctx, id)
}

// ListDrafts enumerates authored protocols without implicitly enabling them.
func (service *Service) ListDrafts(ctx context.Context) ([]Draft, error) {
	return service.repository.ListProtocolDrafts(ctx)
}

// VerifyDraft creates immutable evidence for exactly the selected draft hash.
// Concurrent edits cannot change the definition being verified.
func (service *Service) VerifyDraft(ctx context.Context, id, expectedDraftHash string) (Revision, VerificationReport, error) {
	draft, err := service.repository.ReadProtocolDraft(ctx, id)
	if err != nil {
		return Revision{}, VerificationReport{}, err
	}
	if draft.Hash != expectedDraftHash {
		return Revision{}, VerificationReport{}, ErrRevisionConflict
	}
	compiled, issues := service.compiler.compilePackageValue(draft.Definition)
	if err := IssuesError(issues); err != nil {
		return Revision{}, VerificationReport{}, err
	}
	if compiled.Identity().DefinitionID != id {
		return Revision{}, VerificationReport{}, draftInputError("/spec/id", fmt.Errorf("stored definition ID does not match the selected draft"))
	}
	revision := Revision{ProtocolID: id, Hash: compiled.hash, Definition: draft.Definition, CreatedAt: time.Now().UTC()}
	report := Verify(ctx, compiled)
	if err := ctx.Err(); err != nil {
		return Revision{}, VerificationReport{}, err
	}
	// The report binds its immutable revision even if the editable draft moves.
	// Activation always names the chosen revision rather than "latest".
	if err := service.repository.SaveProtocolRevision(ctx, revision); err != nil {
		return Revision{}, VerificationReport{}, err
	}
	if err := service.repository.SaveProtocolReport(ctx, id, revision.Hash, report); err != nil {
		return Revision{}, VerificationReport{}, err
	}
	return revision, report, nil
}

// Revisions lists retained definitions for comparison and explicit rollback.
func (service *Service) Revisions(ctx context.Context, id string) ([]Revision, error) {
	return service.repository.ListProtocolRevisions(ctx, id)
}

// Activate compiles and verifies evidence before atomically publishing a
// revision. Requests that already pinned the old pointer remain unaffected.
func (service *Service) Activate(ctx context.Context, id, hash, expectedActive string) (Activation, error) {
	if IsPresetProtocolID(id) {
		return Activation{}, draftInputError("/id", fmt.Errorf("preset protocol %q is read-only and refreshes with the engine", id))
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	compiled, err := service.loadVerifiedRevision(ctx, id, hash)
	if err != nil {
		return Activation{}, err
	}
	if err := ctx.Err(); err != nil {
		return Activation{}, err
	}
	activation, err := service.repository.SetProtocolActivation(ctx, id, hash, expectedActive)
	if err != nil {
		return Activation{}, err
	}
	service.publishActivatedRevision(id, compiled)
	return activation, nil
}

func (service *Service) publishActivatedRevision(id string, compiled *Compiled) {
	current := service.snapshot.Load()
	entries := make(map[string]*Compiled, len(current.entries)+1)
	for key, entry := range current.entries {
		entries[key] = entry
	}
	entries[id] = compiled
	failures := service.View().Failures()
	delete(failures, id)
	service.publishSnapshot(entries, failures)
}

// Rollback activates only current, verified revisions. Legacy rollback sources
// are transformed and receive new offline evidence before the active CAS.
func (service *Service) Rollback(ctx context.Context, id, hash, expectedActive string) (Activation, error) {
	if IsPresetProtocolID(id) {
		return service.Activate(ctx, id, hash, expectedActive)
	}
	previous, err := service.repository.ReadProtocolRevision(ctx, id, hash)
	if err != nil {
		return Activation{}, err
	}
	migrated, receipt, err := service.compiler.MigratePackage(previous.Definition)
	if err != nil {
		return Activation{}, err
	}
	if receipt == nil {
		return service.Activate(ctx, id, hash, expectedActive)
	}
	repository, ok := service.repository.(LegacyRevisionRepository)
	if !ok {
		return Activation{}, draftInputError("/schemaVersion", fmt.Errorf("repository cannot authenticate a legacy rollback source"))
	}
	versions, err := repository.LegacyProtocolCompilerVersions(ctx, id, hash)
	if err != nil {
		return Activation{}, err
	}
	if !service.compiler.LegacyRevisionMatches(previous, versions) {
		return Activation{}, draftInputError("/schemaVersion", fmt.Errorf("legacy rollback source does not match its stored content hash"))
	}
	compiled, issues := service.compiler.compilePackageValue(migrated)
	if err := IssuesError(issues); err != nil {
		return Activation{}, err
	}
	if compiled.Identity().DefinitionID != id || !receipt.Verifies(previous.Definition, migrated) {
		return Activation{}, draftInputError("/spec/id", fmt.Errorf("rollback source has an inconsistent identity or migration digest"))
	}
	report := Verify(ctx, compiled)
	if err := ctx.Err(); err != nil {
		return Activation{}, err
	}
	if err := IssuesError(CanActivate(compiled, report)); err != nil {
		return Activation{}, err
	}
	repositoryTx, ok := service.repository.(legacyRollbackRepository)
	if !ok {
		return Activation{}, draftInputError("/schemaVersion", fmt.Errorf("repository cannot atomically publish a migrated rollback"))
	}
	revision := Revision{ProtocolID: id, Hash: compiled.hash, Definition: migrated, CreatedAt: time.Now().UTC()}
	service.mu.Lock()
	defer service.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Activation{}, err
	}
	activation, err := repositoryTx.ActivateMigratedProtocol(ctx, previous, revision, *receipt, report, expectedActive)
	if err != nil {
		return Activation{}, err
	}
	service.publishActivatedRevision(id, compiled)
	return activation, nil
}

// Reload publishes all persisted active revisions in one atomic snapshot.
// Failure leaves the previous snapshot intact and returns repair diagnostics.
func (service *Service) Reload(ctx context.Context) error {
	return service.reload(ctx, false, nil, nil)
}

// ReloadAvailable keeps healthy protocols executable when an old custom
// revision fails current-engine verification. Preset failures remain blocking.
func (service *Service) ReloadAvailable(ctx context.Context, requiredIDs ...string) error {
	return service.reload(ctx, true, nil, nil, requiredIDs...)
}

func (service *Service) reload(ctx context.Context, shouldIsolate bool, compilations map[string]sessionCompilation, unavailable map[string]unavailableCompilation, requiredIDs ...string) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	activations, err := service.repository.ListProtocolActivations(ctx)
	if err != nil {
		return err
	}
	entries := make(map[string]*Compiled, len(activations))
	failures := map[string]string{}
	for _, active := range activations {
		if failure := unavailable[active.ProtocolID]; failure.err != nil && failure.hash == active.RevisionHash && shouldIsolate && !IsPresetProtocolID(active.ProtocolID) {
			failures[active.ProtocolID] = failure.err.Error()
			continue
		}
		compiled, err := service.loadVerifiedCompilation(ctx, active.ProtocolID, active.RevisionHash, compilations)
		if err != nil {
			if shouldIsolate && !IsPresetProtocolID(active.ProtocolID) {
				failures[active.ProtocolID] = err.Error()
				continue
			}
			return fmt.Errorf("reload protocol %s: %w", active.ProtocolID, err)
		}
		entries[active.ProtocolID] = compiled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, id := range requiredIDs {
		if entries[id] == nil {
			return fmt.Errorf("reload protocol %s: required preset is not available", id)
		}
	}
	service.publishSnapshot(entries, failures)
	return nil
}

// RemoveActive serializes archival with activation/reload. The immutable view
// already held by an in-flight request remains usable after publication.
func (service *Service) RemoveActive(id string, commit func() error) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	if err := commit(); err != nil {
		return err
	}
	entries := make(map[string]*Compiled)
	for key, compiled := range service.snapshot.Load().entries {
		if key != id {
			entries[key] = compiled
		}
	}
	failures := service.View().Failures()
	delete(failures, id)
	service.publishSnapshot(entries, failures)
	return nil
}

// DeleteRetained serializes durable history deletion and graph eviction with
// activation. Graphs already pinned by requests stay valid; reuse grants no authority.
func (service *Service) DeleteRetained(id, hash string, commit func() error) error {
	if IsPresetProtocolID(id) {
		return draftInputError("/id", fmt.Errorf("preset protocol %q is read-only; its history refreshes with the engine", id))
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if compiled, ok := service.Pin(id); ok && compiled.Hash() == hash {
		return ErrRevisionConflict
	}
	if err := commit(); err != nil {
		return err
	}
	service.dropRetained(id + "/" + hash)
	return nil
}

func (service *Service) loadVerifiedRevision(ctx context.Context, id, hash string) (*Compiled, error) {
	return service.loadVerifiedCompilation(ctx, id, hash, nil)
}

func (service *Service) loadVerifiedCompilation(ctx context.Context, id, hash string, compilations map[string]sessionCompilation) (*Compiled, error) {
	revision, err := service.repository.ReadProtocolRevision(ctx, id, hash)
	if err != nil {
		return nil, err
	}
	admitted, hasAdmission := compilations[id]
	compiled := admitted.compiled
	if !hasAdmission || admitted.source != revision.Definition {
		var issues []ConversionIssue
		compiled, issues = service.compiler.compilePackageValue(revision.Definition)
		if err := IssuesError(issues); err != nil {
			return nil, err
		}
	}
	if compiled.identity.DefinitionID != id || compiled.hash != hash {
		return nil, fmt.Errorf("stored revision identity/hash mismatch")
	}
	report, err := service.repository.ReadProtocolReport(ctx, id, hash)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, &ConversionError{
				Issues: []ConversionIssue{verificationIssue(compiled, "", "/verification", VerificationRequired, "this revision has no offline report for the current compiler", "")},
				Cause:  err,
			}
		}
		return nil, err
	}
	if err := IssuesError(CanActivate(compiled, report)); err != nil {
		return nil, err
	}
	return compiled, nil
}

// --- schema.go ---

type SchemaCatalog struct {
	Conversion      map[string]any  `json:"conversion"`
	SchemaVersion   int             `json:"schemaVersion"`
	PackageVersion  int             `json:"packageVersion"`
	DSLVersion      int             `json:"dslVersion"`
	CompilerVersion string          `json:"compilerVersion"`
	Directions      []Direction     `json:"directions"`
	Transports      []Transport     `json:"transports"`
	OperationKinds  []string        `json:"operationKinds"`
	Capabilities    []Capability    `json:"capabilities"`
	Events          []EventType     `json:"events"`
	Diagnostics     []IssueCode     `json:"diagnostics"`
	EngineFeatures  []string        `json:"engineFeatures"`
	Operations      []OperationInfo `json:"mappingOperations"`
	Package         map[string]any  `json:"packageSchema"`
	Spec            map[string]any  `json:"specSchema"`
	Mapping         map[string]any  `json:"mappingSchema"`
	Semantic        map[string]any  `json:"semanticSchema"`
	Binding         map[string]any  `json:"bindingSchema"`
	Limits          Limits          `json:"limits"`
}

type schemaTemplates struct {
	packageDocument []byte
	spec            []byte
	mapping         []byte
	binding         []byte
	conversion      []byte
	semantic        map[string][]byte
}

// Only fixed Go contracts are shared. Every caller decodes its own mutable maps.
var loadSchemaTemplates = sync.OnceValue(buildSchemaTemplates)

// Schema combines the package language with this compiler's features and limits.
func (compiler *Compiler) Schema() SchemaCatalog {
	catalog := DescribeSchema()
	catalog.Limits = compiler.limits
	catalog.EngineFeatures = sortedKeys(compiler.features)
	return catalog
}

// DescribeSchema returns fresh schema/catalog objects without registry state.
func DescribeSchema() SchemaCatalog {
	templates := loadSchemaTemplates()
	binding := decodeSchemaTemplate(templates.binding)
	// semanticSchema is a catalog of named roots, not a single object schema.
	// Keep its existing envelope and shared local-reference namespace.
	definitions := make(map[string]any)
	semantic := map[string]any{"$schema": jsonschema.Version, "$defs": definitions}
	for name, template := range templates.semantic {
		schema := decodeSchemaTemplate(template)
		for name, definition := range schema["$defs"].(map[string]any) {
			definitions[name] = definition
		}
		delete(schema, "$schema")
		delete(schema, "$defs")
		semantic[name] = schema
	}
	conversionSchema := decodeSchemaTemplate(templates.conversion)
	actionSchemas, actionNames := conversionActionSchemas()
	return SchemaCatalog{
		Conversion: map[string]any{
			"actionSchemas": actionSchemas, "policy": conversionSchema,
			"phases": conversionPhases(), "actions": actionNames,
		},
		SchemaVersion:   ProtocolPackageSchemaVersion,
		PackageVersion:  ProtocolPackageSchemaVersion,
		DSLVersion:      ProtocolDSLVersion,
		CompilerVersion: CompilerVersion,
		Directions:      DirectionCatalog(),
		Transports:      TransportCatalog(),
		OperationKinds:  OperationKindCatalog(),
		Capabilities:    CapabilityCatalog(),
		Events:          EventCatalog(),
		Diagnostics:     DiagnosticCatalog(),
		Operations:      ExpressionCatalog(),
		Package:         decodeSchemaTemplate(templates.packageDocument),
		Spec:            decodeSchemaTemplate(templates.spec),
		Mapping:         decodeSchemaTemplate(templates.mapping),
		Semantic:        semantic,
		Binding:         binding,
		Limits:          DefaultLimits(),
	}
}

func buildSchemaTemplates() schemaTemplates {
	templates := schemaTemplates{
		packageDocument: encodeSchemaTemplate(reflect.TypeFor[ProtocolPackage]()),
		spec:            encodeSchemaTemplate(reflect.TypeFor[ProtocolSpec]()),
		mapping:         encodeSchemaTemplate(reflect.TypeFor[ProtocolMapping]()),
		binding:         encodeSchemaTemplate(reflect.TypeFor[Binding]()),
		semantic:        make(map[string][]byte),
	}
	for name, kind := range map[string]reflect.Type{
		"request": reflect.TypeFor[Request](), "response": reflect.TypeFor[Response](),
		"event": reflect.TypeFor[Event](), "task": reflect.TypeFor[Task](),
		"models": reflect.TypeFor[ModelPage](), "agent": reflect.TypeFor[AgentPreferences](),
		"tokenCount": reflect.TypeFor[TokenCount](),
	} {
		templates.semantic[name] = encodeSchemaTemplate(kind)
	}
	templates.conversion = encodeSchemaTemplate(reflect.TypeFor[ConversionPolicy]())
	return templates
}

func encodeSchemaTemplate(kind reflect.Type) []byte {
	reflector := jsonschema.Reflector{
		// Catalog consumers resolve local $defs references; don't introduce an
		// automatic package-URL $id that would change the resolution base.
		Anonymous: true,
		Mapper: func(kind reflect.Type) *jsonschema.Schema {
			// Value's private representation stores arbitrary exact JSON, including
			// null, false and large numbers. Reflecting its Go struct would wrongly
			// describe a closed, empty object instead of the wire value.
			if kind == reflect.TypeFor[Value]() {
				return &jsonschema.Schema{}
			}
			return nil
		},
	}
	// Preserve SchemaCatalog's map-shaped API. The library's custom marshalers
	// own schema serialization; application-owned encoding/decoding uses Sonic.
	encoded, err := sonic.ConfigStd.Marshal(reflector.ReflectFromType(kind))
	if err != nil {
		panic("encode protocol schema: " + err.Error())
	}
	return encoded
}

func decodeSchemaTemplate(encoded []byte) map[string]any {
	var schema map[string]any
	if err := sonic.ConfigStd.Unmarshal(encoded, &schema); err != nil {
		panic("decode protocol schema: " + err.Error())
	}
	return schema
}
