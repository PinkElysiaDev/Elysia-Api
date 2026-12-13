package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

// --- runtime.go ---

func (compiled *Compiled) DecodeRequest(ctx context.Context, body []byte, options EvaluationContext) (*Request, error) {
	return compiled.decodeRequest(ctx, body, options, nil)
}

func (compiled *Compiled) decodeRequest(ctx context.Context, body []byte, options EvaluationContext, boundScope *Scope) (result *Request, err error) {
	input, err := ParseObservedValue(ctx, DecodeRequest, body)
	if err != nil {
		return nil, compiled.runtimeError(DecodeRequest, err)
	}
	return compiled.decodeRequestValue(ctx, input, options, boundScope)
}

// DecodeRequestText decodes immutable transport text without a redundant
// jsonutil.ValidString pre-pass when a strict SWAR native decoder handles it.
func (compiled *Compiled) DecodeRequestText(ctx context.Context, body string, options EvaluationContext) (*Request, Value, error) {
	if compiled.nativeCodec != nil && compiled.nativeCodec.DecodeRequest != nil && compiled.mappings[DecodeRequest].hasCoreOutputPlan {
		rawVal := Value{raw: body}
		if req, handled, err := compiled.nativeCodec.DecodeRequest(ctx, compiled, rawVal, options); handled {
			return req, rawVal, compiled.runtimeError(DecodeRequest, err)
		}
	}
	input, err := ParseObservedValueText(ctx, DecodeRequest, body)
	if err != nil {
		return nil, Value{}, compiled.runtimeError(DecodeRequest, err)
	}
	req, err := compiled.decodeRequestValue(ctx, input, options, nil)
	return req, input, err
}

// DecodeRequestValue accepts an already validated immutable wire document.
// Only syntax validation/copying is reused; scopes, semantic/mapping budgets,
// schemas, capability checks and candidate-owned containers are still evaluated.
func (compiled *Compiled) DecodeRequestValue(ctx context.Context, input Value, options EvaluationContext) (*Request, error) {
	return compiled.decodeRequestValue(ctx, input, options, nil)
}

func (compiled *Compiled) decodeRequestValue(ctx context.Context, input Value, options EvaluationContext, boundScope *Scope) (result *Request, err error) {
	defer func() { err = compiled.runtimeError(DecodeRequest, err) }()
	ctx = withDocumentMetrics(ctx, input.Len())
	if input.IsZero() {
		return nil, fmt.Errorf("invalid JSON value")
	}
	if boundScope == nil && compiled.nativeCodec != nil && compiled.nativeCodec.DecodeRequest != nil && compiled.mappings[DecodeRequest].hasCoreOutputPlan {
		if req, handled, err := compiled.nativeCodec.DecodeRequest(ctx, compiled, input, options); handled {
			return req, err
		}
	}

	options, _, err = compiled.ExtractContinuations(ctx, input, options)
	if err != nil {
		return nil, err
	}

	if compiled.native.Preserve || compiled.mappings[DecodeRequest].hasCoreOutputPlan {
		options = options.withInputView(input)
		options.valueReader = &options.inputView.borrowed
	}
	request, err := decodeCore[Request](ctx, compiled, DecodeRequest, input, options)
	if err != nil {
		return nil, err
	}
	request.continuationInput = options.continuationInput

	var baseline *Request
	wantWorkspace := compiled.native.Preserve && compiled.supportsRequestWorkspace() && compiled.mappings[DecodeRequest].canReuseRequestDecode && options.canReuseRequestDecode()
	readOnlyResolver := options.ResolveRequestScope == nil || options.readOnlyScopeResolver
	if wantWorkspace && !readOnlyResolver {
		baseline = cloneRequestSemantic(request)
	}
	request, err = compiled.finishDecodedRequest(ctx, input, request, options, boundScope)
	if err == nil && wantWorkspace {
		if baseline == nil && request.verdict != nil {
			baseline = request.verdict.snapshot
		}
		if baseline != nil {
			compiled.attachRequestWorkspace(ctx, request, baseline, options)
			// A resolver may edit the request while authorizing it. Its result is
			// not the original decoder's baseline, even if the scope is unchanged.
			if readOnlyResolver && request.verdict != nil {
				request.Native.requestWorkspace.finished = request.verdict.snapshot
			}
		}
	}
	return request, err
}

func (compiled *Compiled) finishDecodedRequest(ctx context.Context, input Value, request *Request, options EvaluationContext, boundScope *Scope) (*Request, error) {
	sourceContext := &NativeRequestContext{Scope: options.Scope, Values: maps.Clone(options.Values), InterleavedThinking: options.InterleavedThinking}
	if options.valueReader != nil {
		detachRequestResources(request)
	}
	request.Source = compiled.identity
	if err := validateRequestContext(request); err != nil {
		return nil, err
	}
	if boundScope != nil {
		options.Scope = *boundScope
	} else if options.ResolveRequestScope != nil {
		scope, err := options.ResolveRequestScope(request)
		if err != nil {
			return nil, err
		}
		options.Scope = scope
	}
	request.Native = nil
	if compiled.native.Preserve {
		request.Native = &Native{Source: Provenance{Protocol: compiled.identity, Direction: DecodeRequest, Scope: options.Scope}, Value: input, RequestContext: sourceContext}
	}
	if err := stampResourceScopes(request, options.Scope); err != nil {
		return nil, err
	}
	compiled.stampRequestProvenance(request, options.Scope)
	if err := checkDocumentSemantic(ctx, request, semanticLimits(compiled.wireLimits(ctx, DecodeRequest))); err != nil {
		return nil, err
	}
	target := compiled.target(DecodeRequest, options)
	target.Direction = EncodeRequest
	limits := semanticLimits(compiled.nativeLimits(ctx, EncodeRequest))
	if err := IssuesError(CheckRequest(request, target, limits)); err != nil {
		return nil, err
	}
	// A scope resolver runs after context validation and may edit arbitrary
	// content. Do not certify its output with the earlier context pass: the
	// next boundary must revalidate it, preserving existing error precedence.
	// Without a mutating callback only gateway-owned provenance was stamped meanwhile.
	if options.ResolveRequestScope == nil || options.readOnlyScopeResolver {
		retainRequestVerdict(request, target, limits)
	}
	return request, nil
}

// EncodeRequest validates capabilities and evaluates only the author's declared
// mapping. Native replay and explicit edits are handled by the preservation
// layer; unknown fields are never copied to a foreign protocol by this method.
func (compiled *Compiled) EncodeRequest(ctx context.Context, request *Request, options EvaluationContext) (result []byte, err error) {
	output, err := compiled.EncodeRequestValue(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// EncodeRequestValue retains the owned immutable result through internal
// validation boundaries. Public byte encoding still returns an independent copy.
func (compiled *Compiled) EncodeRequestValue(ctx context.Context, request *Request, options EvaluationContext) (result Value, err error) {
	defer func() { err = compiled.runtimeError(EncodeRequest, err) }()
	ctx = options.withWireValidationContext(ctx)
	if request != nil && request.Native != nil {
		ctx = withDocumentMetrics(ctx, request.Native.Value.Len())
	}
	if err := ctx.Err(); err != nil {
		return Value{}, err
	}
	if compiled.nativeCodec != nil && compiled.nativeCodec.EncodeRequest != nil && compiled.mappings[EncodeRequest].hasCoreInputPlan && (request == nil || request.continuationInput == nil) {
		if out, handled, err := compiled.nativeCodec.EncodeRequest(ctx, compiled, request, options); handled {
			return out, err
		}
	}
	inputLimits, _, _ := compiled.mappingLimits(ctx, EncodeRequest)
	if err := checkDocumentSemantic(ctx, request, inputLimits); err != nil {
		return Value{}, err
	}
	if err := validateRequestContext(request); err != nil {
		return Value{}, err
	}
	if request != nil && request.continuationInput != nil {
		if !request.continuationsAccepted {
			return Value{}, operationMetadataError("/continuation", "selected continuation carriers have not been authenticated")
		}
		if native := request.Native; native != nil && (native.Value != request.continuationInput.input || native.Source.Protocol != request.continuationInput.compiled.identity || native.Source.Path != "") {
			return Value{}, operationMetadataError("/continuation", "request native no longer matches its authenticated carrier source")
		}
		options.continuationInput = request.continuationInput
	}
	target := compiled.target(EncodeRequest, options)
	if err := IssuesError(CheckRequest(request, target, semanticLimits(compiled.nativeLimits(ctx, EncodeRequest)))); err != nil {
		return Value{}, err
	}
	if compiled.native.Preserve && request.Native != nil && CanPreserveNative(request.Native.Source, target) {
		options.requestReplay = newRequestReplay(compiled, options)
		options.requestReplay.current = request
		options.nativeRegions = compiled.newNativeRegionReplay(ctx, EncodeRequest, request, request.Native, options)
		if options.nativeRegions != nil {
			defer releaseNativeRegionReplay(options.nativeRegions)
		}
	}
	output, err := encodeCore(ctx, compiled, EncodeRequest, request, options)
	if err != nil {
		return Value{}, err
	}
	output, err = compiled.preserveMappedNative(ctx, EncodeRequest, request.Native, output, options)
	if err != nil {
		return Value{}, err
	}
	return output, nil
}

// DecodeResponse executes the independent upstream response mapping.
func (compiled *Compiled) DecodeResponse(ctx context.Context, body []byte, options EvaluationContext) (*Response, error) {
	input, err := ParseObservedValue(ctx, DecodeResponse, body)
	if err != nil {
		return nil, compiled.runtimeError(DecodeResponse, err)
	}
	return compiled.DecodeResponseValue(ctx, input, options)
}

// DecodeResponseText decodes owned immutable transport storage and returns the
// same wire snapshot for scoped field attribution, including without native replay.
func (compiled *Compiled) DecodeResponseText(ctx context.Context, body string, options EvaluationContext) (*Response, Value, error) {
	if compiled.nativeCodec != nil && compiled.nativeCodec.DecodeResponse != nil && compiled.mappings[DecodeResponse].hasCoreOutputPlan {
		rawVal := Value{raw: body}
		if resp, handled, err := compiled.nativeCodec.DecodeResponse(ctx, compiled, rawVal, options); handled {
			return resp, rawVal, compiled.runtimeError(DecodeResponse, err)
		}
	}
	input, err := ParseObservedValueText(ctx, DecodeResponse, body)
	if err != nil {
		return nil, Value{}, compiled.runtimeError(DecodeResponse, err)
	}
	response, err := compiled.DecodeResponseValue(ctx, input, options)
	return response, input, err
}

// DecodeResponseValue consumes immutable wire without a second transport copy.
func (compiled *Compiled) DecodeResponseValue(ctx context.Context, input Value, options EvaluationContext) (result *Response, err error) {
	defer func() { err = compiled.runtimeError(DecodeResponse, err) }()
	if compiled.nativeCodec != nil && compiled.nativeCodec.DecodeResponse != nil && compiled.mappings[DecodeResponse].hasCoreOutputPlan {
		if resp, handled, err := compiled.nativeCodec.DecodeResponse(ctx, compiled, input, options); handled {
			return resp, err
		}
	}
	response, err := decodeCore[Response](ctx, compiled, DecodeResponse, input, options)
	if err != nil {
		return nil, err
	}
	if compiled.mappings[DecodeResponse].hasCoreOutputPlan {
		detachNodeResources(response.Content)
	}
	response, err = compiled.finishDecodedResponse(input, response, options)
	if err == nil {
		compiled.captureResponseReplay(ctx, response, options)
	}
	return response, err
}

func (compiled *Compiled) finishDecodedResponse(input Value, response *Response, options EvaluationContext) (*Response, error) {
	response.Source = compiled.identity
	response.Native = nil
	if compiled.native.Preserve {
		response.Native = &Native{Source: Provenance{Protocol: compiled.identity, Direction: DecodeResponse, Scope: options.Scope}, Value: input}
	}
	if err := stampNodeScopes(response.Content, options.Scope); err != nil {
		return nil, err
	}
	compiled.stampNodeProvenance(response.Content, DecodeResponse, options.Scope)
	target := compiled.target(DecodeResponse, options)
	target.Direction = EncodeResponse
	if err := IssuesError(CheckResponse(response, target, compiled.limits)); err != nil {
		return nil, err
	}
	return response, nil
}

// EncodeResponse executes the independently authored client response mapping.
func (compiled *Compiled) EncodeResponse(ctx context.Context, response *Response, options EvaluationContext) (result []byte, err error) {
	value, err := compiled.EncodeResponseValue(ctx, response, options)
	if err != nil {
		return nil, err
	}
	return value.Bytes(), nil
}

// EncodeResponseValue keeps the immutable response through carrier and final
// delivery validation; byte encoding remains the public owned-copy boundary.
func (compiled *Compiled) EncodeResponseValue(ctx context.Context, response *Response, options EvaluationContext) (result Value, err error) {
	defer func() { err = compiled.runtimeError(EncodeResponse, err) }()
	ctx = options.withWireValidationContext(ctx)
	if compiled.nativeCodec != nil && compiled.nativeCodec.EncodeResponse != nil && compiled.mappings[EncodeResponse].hasCoreInputPlan {
		if out, handled, err := compiled.nativeCodec.EncodeResponse(ctx, compiled, response, options); handled {
			return out, err
		}
	}
	if err := IssuesError(CheckResponse(response, compiled.target(EncodeResponse, options), compiled.limits)); err != nil {
		return Value{}, err
	}
	if err := compiled.ValidateResponseReferences(ctx, response); err != nil {
		return Value{}, err
	}
	options.nativeRegions = compiled.newNativeRegionReplay(ctx, EncodeResponse, response, response.Native, options)
	if options.nativeRegions != nil {
		defer releaseNativeRegionReplay(options.nativeRegions)
	}
	output, err := encodeCore(ctx, compiled, EncodeResponse, response, options)
	if err != nil {
		return Value{}, err
	}
	options.responseCurrent = response
	output, err = compiled.preserveMappedNative(ctx, EncodeResponse, response.Native, output, options)
	if err != nil {
		return Value{}, err
	}
	return output, nil
}

// DecodeEvents maps a wire frame to ordered semantic events. Lifecycle and
// association validation belongs to one per-stream state, outside this immutable
// compiled object.
func (compiled *Compiled) DecodeEvents(ctx context.Context, frame Value, options EvaluationContext) ([]Event, error) {
	return compiled.decodeEvents(ctx, DecodeEvent, frame, options)
}

// DecodeClientEvents decodes the independent client-to-upstream session lane.
func (compiled *Compiled) DecodeClientEvents(ctx context.Context, frame Value, options EvaluationContext) ([]Event, error) {
	return compiled.decodeEvents(ctx, DecodeClientEvent, frame, options)
}

func (compiled *Compiled) decodeEvents(ctx context.Context, direction Direction, frame Value, options EvaluationContext) (result []Event, err error) {
	options, transaction, err := compiled.beginPackageTransaction(direction, options)
	if err != nil {
		return nil, compiled.runtimeError(direction, err)
	}
	if !options.previewStreamState {
		defer func() { transaction.finish(err) }()
	}
	defer func() { err = compiled.runtimeError(direction, err) }()
	if options.transportControl == nil {
		options.transportControl = new(bool)
	}
	events, err := compiled.decodeEventValues(ctx, direction, frame, options)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 && !options.compoundFrame && !*options.transportControl && !compiled.mappings[direction].canDeferEvents {
		return nil, streamIssue(UpstreamContractViolation, "/events", "a wire event must produce at least one semantic event")
	}
	if compiled.native.Preserve && len(events) > 1 && !options.compoundFrame {
		return nil, IssuesError([]ConversionIssue{{Code: UnsupportedNative, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "decode", Path: "/directions/" + string(direction), Reason: "native frame preservation requires a single semantic event per frame", Suggestion: "Use a compound response/item event or disable native replay and verify the explicit event mappings."}})
	}
	for index := range events {
		event := &events[index]
		event.Source = compiled.identity
		if compiled.mappings[direction].hasCoreOutputPlan {
			detachEventResources(event)
		}
		if err := compiled.stampEventProvenance(event, direction, options.Scope); err != nil {
			return nil, err
		}
		event.Native = nil
		receipt := options.inputView.frameReceipt()
		isAuxiliary := receipt != nil && receipt.class == wireFrameAuxiliary
		if isAuxiliary || compiled.native.Preserve && !*options.transportControl && (!options.compoundFrame || event.Type == NativeEvent) {
			event.Native = &Native{Source: Provenance{Protocol: compiled.identity, Direction: direction, Scope: options.Scope}, Value: frame}

		}
		if isAuxiliary {
			if len(events) != 1 {
				return nil, streamIssue(UnsupportedNative, "/events", "one auxiliary frame must map to one isolated native event")
			}
			if err := receipt.attach(event); err != nil {
				return nil, err
			}
		}
		if receipt != nil && receipt.class == wireFrameState {
			if len(events) != 1 {
				return nil, streamIssue(UnsupportedNative, "/events", "one state frame must map to one isolated control event")
			}
			if err := receipt.attachControl(event, options.inputView); err != nil {
				return nil, err
			}
		}
		target := compiled.target(direction, options)
		target.Direction = eventEncoder(direction)
		if err := IssuesError(CheckEvent(*event, target, compiled.limits)); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func (compiled *Compiled) stampRequestProvenance(request *Request, scope Scope) {
	compiled.stampNodeProvenance(request.Content, DecodeRequest, scope)
	for index := range request.Tools {
		compiled.stampNative(request.Tools[index].Native, DecodeRequest, scope)
	}
}

func (compiled *Compiled) stampNodeProvenance(nodes []Node, direction Direction, scope Scope) {
	for index := range nodes {
		compiled.stampNodeOrigin(&nodes[index], direction, scope)
		compiled.stampNodeProvenance(nodes[index].Children, direction, scope)
		compiled.stampNodeProvenance(nodes[index].ReasoningContent, direction, scope)
	}
}

func (compiled *Compiled) stampNodeOrigin(node *Node, direction Direction, scope Scope) {
	compiled.stampNative(node.Native, direction, scope)
	if node.Source != nil {
		origin := *node.Source
		origin.Protocol, origin.Direction, origin.Scope = compiled.identity, direction, scope
		node.Source = &origin
	} else if node.Native != nil {
		origin := node.Native.Source
		node.Source = &origin
	}
}

func (compiled *Compiled) stampNative(native *Native, direction Direction, scope Scope) {
	if native != nil {
		native.Source.Protocol, native.Source.Direction, native.Source.Scope = compiled.identity, direction, scope
	}
}

func (compiled *Compiled) stampEventProvenance(event *Event, direction Direction, scope Scope) error {
	compiled.stampNative(event.Unmapped, direction, scope)
	if event.Request != nil {

		event.Request.Source = compiled.identity
		compiled.stampNative(event.Request.Native, direction, scope)
		if err := stampResourceScopes(event.Request, scope); err != nil {
			return err
		}
		compiled.stampNodeProvenance(event.Request.Content, direction, scope)
		for index := range event.Request.Tools {
			compiled.stampNative(event.Request.Tools[index].Native, direction, scope)
		}
	}
	if event.Item != nil {
		if err := stampNodeScope(event.Item, scope); err != nil {
			return err
		}
		compiled.stampNodeOrigin(event.Item, direction, scope)
		compiled.stampNodeProvenance(event.Item.Children, direction, scope)
		compiled.stampNodeProvenance(event.Item.ReasoningContent, direction, scope)
	}
	if event.Response != nil {

		event.Response.Source = compiled.identity
		compiled.stampNative(event.Response.Native, direction, scope)
		if err := stampNodeScopes(event.Response.Content, scope); err != nil {
			return err
		}
		compiled.stampNodeProvenance(event.Response.Content, direction, scope)
	}
	if event.Media != nil {
		return stampResourceScope(&event.Media.Reference, scope)
	}
	return nil
}

// EncodeEvent emits a declared event body; transport framing remains separate.
func (compiled *Compiled) EncodeEvent(ctx context.Context, event Event, options EvaluationContext) (Value, error) {
	return compiled.encodeEvent(ctx, EncodeEvent, event, options)
}

// EncodeUpstreamEvent encodes a validated client session event for the upstream.
func (compiled *Compiled) EncodeUpstreamEvent(ctx context.Context, event Event, options EvaluationContext) (Value, error) {
	return compiled.encodeEvent(ctx, EncodeUpstreamEvent, event, options)
}

func (compiled *Compiled) encodeEvent(ctx context.Context, direction Direction, event Event, options EvaluationContext) (result Value, err error) {
	return compiled.encodeEventAfterCheck(ctx, direction, event, options, false)
}

func (compiled *Compiled) encodeEventAfterCheck(ctx context.Context, direction Direction, event Event, options EvaluationContext, alreadyChecked bool) (result Value, err error) {
	options, transaction, err := compiled.beginPackageTransaction(direction, options)
	if err != nil {
		return Value{}, compiled.runtimeError(direction, err)
	}
	defer func() { transaction.finish(err) }()
	defer func() { err = compiled.runtimeError(direction, err) }()
	if !alreadyChecked {
		if err := IssuesError(CheckEvent(event, compiled.target(direction, options), compiled.limits)); err != nil {
			return Value{}, err
		}
	}
	preview := compiled.eventNativePreview(direction, event.Native, options)
	output, err := compiled.encodeEventValue(ctx, direction, event, options)
	if err != nil {
		return Value{}, err
	}
	return compiled.preserveMappedNative(ctx, direction, event.Native, output, preview)
}

func (compiled *Compiled) eventNativePreview(direction Direction, native *Native, options EvaluationContext) EvaluationContext {
	if !compiled.native.Preserve || native == nil || !CanPreserveNative(native.Source, compiled.target(direction, options)) {
		return options
	}
	options.previewStreamState = true
	options.Diagnostics = nil
	options.State = options.State.previewNative()
	options.packageTransaction = options.packageTransaction.previewNative()
	return options
}

func (compiled *Compiled) canReconcileEventWire(direction Direction, original, before, after Value) bool {
	if valueType(original) != valueType(before) || valueType(before) != valueType(after) {
		return false
	}
	contract := compiled.selectFinalWireContract(direction).packageStream
	if contract == nil || len(contract.discriminator.pointer) == 0 || contract.discriminator.value.isBound() {
		return true
	}
	pointer := contract.discriminator.pointer
	first, _ := readValuePointerWithin(original, pointer, nil)
	second, _ := readValuePointerWithin(before, pointer, nil)
	third, _ := readValuePointerWithin(after, pointer, nil)
	return first.IsZero() || second.IsZero() || third.IsZero() || equalValues(first, second) && equalValues(second, third)
}

func (compiled *Compiled) runtimeError(direction Direction, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	err = resourceIssue(err, compiled.identity, direction, "runtime")
	var conversion *ConversionError
	if errors.As(err, &conversion) {
		issues := append([]ConversionIssue(nil), conversion.Issues...)
		for index := range issues {
			if issues[index].Protocol.DefinitionID == "" {
				issues[index].Protocol = compiled.identity
			}
			if issues[index].Direction == "" {
				issues[index].Direction = direction
			}
		}
		annotated := &ConversionError{Cause: err, Issues: issues, CandidateOnly: conversion.CandidateOnly}
		var failure *GenerationFailure
		if errors.As(err, &failure) {
			return errors.Join(failure, annotated)
		}
		return annotated
	}
	code := InvalidInput
	if direction == DecodeResponse || direction == DecodeEvent {
		code = UpstreamContractViolation
	}
	return &ConversionError{Cause: err, Issues: []ConversionIssue{{Code: code, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "runtime", Path: "/", Reason: err.Error(), Suggestion: "Correct the wire input or semantic mapping and verify the revision again."}}}
}

// AnnotateSourceEventError attaches the pinned source to replay errors raised
// outside the decoder, so EOF failures retain the same diagnostic provenance.
func (compiled *Compiled) AnnotateSourceEventError(err error) error {
	return compiled.runtimeError(DecodeEvent, err)
}

func stampResourceScopes(request *Request, scope Scope) error {
	if err := stampRequestHeaderScopes(request, scope); err != nil {
		return err
	}
	return stampNodeScopes(request.Content, scope)
}

func stampRequestHeaderScopes(request *Request, scope Scope) error {
	if err := stampItemScopes(request.Resources, request.Cache, scope); err != nil {
		return err
	}
	for index := range request.Tools {
		if err := stampCacheScopes(request.Tools[index].Cache, scope); err != nil {
			return err
		}
	}
	return nil
}

func stampNodeScopes(nodes []Node, scope Scope) error {
	for index := range nodes {
		if err := stampNodeScope(&nodes[index], scope); err != nil {
			return err
		}
	}
	return nil
}

func stampNodeScope(node *Node, scope Scope) error {
	if err := stampItemScopes(node.Resources, node.Cache, scope); err != nil {
		return err
	}
	if err := stampNodeScopes(node.Children, scope); err != nil {
		return err
	}
	return stampNodeScopes(node.ReasoningContent, scope)
}

func stampItemScopes(resources []Resource, cache []CacheIntent, scope Scope) error {
	for index := range resources {
		if err := stampResourceScope(&resources[index], scope); err != nil {
			return err
		}
	}
	return stampCacheScopes(cache, scope)
}

func stampCacheScopes(intents []CacheIntent, scope Scope) error {
	for index := range intents {
		if intents[index].Resource != nil {
			if err := stampResourceScope(intents[index].Resource, scope); err != nil {
				return err
			}
		}
	}
	return nil
}

func stampResourceScope(resource *Resource, scope Scope) error {
	if resource.Scope != (Scope{}) && resource.Scope != scope {
		return fmt.Errorf("resource_scope_mismatch: mapping cannot replace gateway-owned scope")
	}
	resource.Scope = scope
	return nil
}

func (compiled *Compiled) target(direction Direction, options EvaluationContext) Target {
	target := Target{Protocol: compiled.identity, Direction: direction, Scope: options.Scope, Capabilities: compiled.mappings[direction].capabilities}
	if isEventDirection(direction) {
		target.eventEncoderHash = compiled.mappings[eventEncoder(direction)].definitionHash
		target.eventDecoderHash = compiled.mappings[eventDecoder(direction)].definitionHash
	}
	return target
}

// Target binds validation and collection to this revision's core version and
// capabilities. Callers may narrow Capabilities to their authorized binding.
func (compiled *Compiled) Target(direction Direction, scope Scope) Target {
	return compiled.TargetWithCapabilities(direction, scope, compiled.Capabilities(direction))
}

// TargetWithCapabilities binds this revision's core version and direction while
// borrowing the caller's fixed, read-only capability map for the target's lifetime.
// It neither copies the map nor supplies default capabilities when it is nil.
func (compiled *Compiled) TargetWithCapabilities(direction Direction, scope Scope, capabilities CapabilitySet) Target {
	target := compiled.target(direction, EvaluationContext{Scope: scope})
	target.Capabilities = capabilities
	return target
}

func (compiled *Compiled) preserveMappedNative(ctx context.Context, direction Direction, native *Native, output Value, options EvaluationContext) (Value, error) {
	// Reconciliation replays a decoder with an already pinned binding. It must
	// never repeat authorization/routing or choose a new source account.
	options.ResolveRequestScope = nil
	target := compiled.target(direction, options)
	if !compiled.native.Preserve || native == nil || !CanPreserveNative(native.Source, target) {
		return output, nil
	}
	var replay *Compiled
	var original Value
	var baseline any
	var reuseResponseOutput bool
	var err error
	regions := options.nativeRegions
	if direction == EncodeRequest {
		var prepared preparedRequestReplay
		if options.requestReplay != nil {
			prepared, err = options.requestReplay.load(ctx, native)
		} else {
			prepared, err = compiled.prepareRequestReplay(ctx, native, options)
		}
		if err != nil {
			return Value{}, err
		}
		original, replay, baseline = prepared.original, prepared.compiled, prepared.baseline
		currentReplay := options.requestReplay
		options = prepared.options
		options.requestReplay = currentReplay
	} else {
		original, err = ReplayNative(*native, target, nil, compiled.wireLimits(ctx, direction))
		if err != nil {
			return Value{}, err
		}
		view := *compiled
		replay = &view
		switch direction {
		case EncodeResponse:
			// The baseline describes the original wire. Caller preferences
			// belong only to the already-rendered current response.
			hasDeliveryIntent := options.ClientOutput != nil && (options.ClientOutput.RequireContinuationState || options.ClientOutput.CollectUsage ||
				options.ClientOutput.IncludeUsage != nil || !options.ClientOutput.RawStreamOptions.IsZero() || options.ClientOutput.ResponsesStorage != nil)
			options.ClientOutput = nil
			response, err := compiled.responseReplayBaseline(ctx, native, options)
			if err != nil {
				return Value{}, compiled.runtimeError(DecodeResponse, err)
			}
			if response != nil {
				if err := ctx.Err(); err != nil {
					return Value{}, compiled.runtimeError(DecodeResponse, err)
				}
				reuseResponseOutput = !hasDeliveryIntent && compiled.mappings[direction].canReuseResponseReplay && equalResponseReplayInput(options.responseCurrent, response)
			} else {
				options.responseReplay = nil
				response, err = compiled.DecodeResponseValue(ctx, original, options)
				if err != nil {
					return Value{}, err
				}
			}
			baseline = response
		case EncodeEvent, EncodeUpstreamEvent:
			decodeOptions := options
			decodeOptions.previewStreamState, decodeOptions.compoundFrame = true, true
			decodeOptions.Diagnostics = nil
			decodeOptions.State = decodeOptions.State.previewNative()
			decodeOptions.inputView, decodeOptions.valueReader, decodeOptions.transportControl = nil, nil, nil
			decodeOptions.packageTransaction = nil
			events, err := compiled.decodeEvents(ctx, eventDecoder(direction), original, decodeOptions)
			if err != nil {
				return Value{}, err
			}
			if len(events) != 1 {
				return Value{}, fmt.Errorf("native frame must map to exactly one event")
			}
			baseline = &events[0]
		default:
			return Value{}, fmt.Errorf("native reconciliation requires a request or response direction")
		}
	}

	var before, result Value
	var proof wireEmissionProof
	if reuseResponseOutput {
		before = output
	} else if direction == EncodeRequest && options.requestReplay != nil && options.requestReplay.canReuseOutput(ctx) {
		// The synchronous mapping cannot edit its semantic input. An exact
		// witness comparison proves this is also the baseline's output; native
		// provenance, reconciliation and final wire validation still run below.
		before = output
	} else {
		options.matchingWireOutput = output
		if isEventDirection(direction) && compiled.mappings[direction].frameBatch {
			var frames []Value
			frames, err = renderPlannedEventFrames(ctx, replay, direction, baseline.(*Event), options)
			if err == nil && len(frames) != 1 {
				err = fmt.Errorf("native event reconciliation requires one baseline frame")
			}
			if err == nil {
				before = frames[0]
			}
		} else if regions != nil {
			regions.isBaseline = true
			regions.setBaseline(baseline)
			options.nativeRegions = regions
			before, result, proof, err = encodeNativeBaseline(ctx, replay, direction, baseline, options, original, output, compiled.native, compiled.wireLimits(ctx, direction))
		} else {
			before, err = encodePlannedCore(ctx, replay, direction, baseline, options)
		}
		if err != nil {
			return Value{}, err
		}
	}
	if isEventDirection(direction) && !compiled.canReconcileEventWire(direction, original, before, output) {
		return output, compiled.validateWireContract(ctx, direction, output, nil, compiled.wireLimits(ctx, direction))
	}

	if result.IsZero() {
		result, err = compiled.reconcileMappedWire(ctx, direction, native.Source, original, before, output, compiled.wireLimits(ctx, direction))
	}
	if err != nil {
		var resource *ResourceLimitError
		if errors.As(err, &resource) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Value{}, resourceIssue(err, compiled.identity, direction, "preserve")
		}
		return Value{}, IssuesError([]ConversionIssue{{Code: InvalidMutation, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "preserve", Path: native.Source.Path, Reason: err.Error(), Suggestion: "Declare stable array identities or apply an explicit native replacement."}})
	}

	if proof.shape {
		err = compiled.validateWrittenWire(ctx, direction, newInputView(result), compiled.wireLimits(ctx, direction), proof)
	} else {
		err = compiled.validateWireContract(ctx, direction, result, nil, compiled.wireLimits(ctx, direction))
	}
	if err != nil {
		return Value{}, err
	}

	return result, nil
}

// --- evaluation.go ---

type evaluation struct {
	documentTrace              *MaterializationTrace
	documentDirection          Direction
	useEffectInstructions      bool
	hasScopedInput             bool
	control                    *controlEvaluationResources
	cache                      *semanticCache
	coreRequest                *Request
	coreDocument               any
	coreInput                  any
	coreReader                 coreReadContext
	useCoreSlots               bool
	ctx                        context.Context
	input, item, root, context Value
	budget                     *evaluationBudget
	valueReader                *valueReader
	objectReader               *planObjectReader
	inputView                  *inputView
	inputReader, rootReader    func([]string) (JSONOutput, error)
	scopedInput                JSONOutput
	scopedRegister             vmVal
	itemOutput                 *JSONOutput
	itemRegister               vmVal
	itemIndex                  int
	bindings                   []JSONOutput
	streamSlots                []Value
	streamTransaction          *packageStreamTransaction
	documentWalk               uint32
	walkDepth                  int
	capture                    *nativeCaptureState
	native                     *nativeEvaluation
	nativeRegions              *nativeRegionReplay
	indexes                    *indexEvaluationState
	runtime                    evaluationRuntime
}

func (state *evaluation) bindIterationItem(index int, item *JSONOutput, _ ...any) {
	state.itemRegister = vmVal{}
	state.itemIndex, state.item, state.itemOutput = index, item.value, nil
	if item.node != nil || item.embeddedRoot {
		state.itemOutput = item
	}
}

func (state *evaluation) observeDocument(ctx context.Context, direction Direction) {
	state.documentTrace, _ = ctx.Value(materializationTraceKey{}).(*MaterializationTrace)
	state.documentDirection = direction
}

func (state *evaluation) engineRegion() EngineRegion {
	return EngineRegion{Direction: state.documentDirection}
}

func (state *evaluation) noteDocumentInstruction() {
	if state.documentTrace != nil {
		state.documentTrace.noteExpression(state.documentDirection, true)
	}
}

func (state *evaluation) cloneOwnedSpan(raw string) string {
	return strings.Clone(raw)
}

func (state *evaluation) checkWorkBuffer(path string, bytes int) error {
	limit := state.budget.limits.BufferBytes
	if bytes > limit {
		return locateMappingError(path, resourceFailure("evaluation", "bytes", limit, bytes))
	}
	return nil
}

type evaluationRuntime struct {
	continuation          *ContinuationBinding
	continuationInput     *continuationInput
	clientOutput          *ClientOutput
	observedNativeFrame   Value
	isBound               bool
	isInterleavedThinking bool
	scopeModel            string
	outputStream          *packageStreamValidation
	operation             *operationMetadata
	emissionOffset        int
	frameUsage            *Usage
	hasFrameUsage         bool
}

func bindEvaluationRuntime(compiled *Compiled, direction Direction, options EvaluationContext) evaluationRuntime {
	scopeModel := options.Scope.Model
	if (direction == EncodeResponse || direction == EncodeEvent) && !options.clientModel.IsZero() {
		var alias string
		if options.clientModel.Decode(&alias) == nil && alias != "" {
			scopeModel = alias
		}
	}
	runtime := evaluationRuntime{clientOutput: options.ClientOutput, observedNativeFrame: options.observedNativeFrame, isBound: true, isInterleavedThinking: options.InterleavedThinking, scopeModel: scopeModel, operation: options.operation, emissionOffset: options.emissionOffset}
	runtime.continuation, runtime.continuationInput = options.continuation, options.continuationInput
	stream := options.outputStream
	if stream != nil && direction == EncodeEvent && stream.direction == EncodeEvent && stream.packageStream != nil &&
		compiled.hash == stream.compiled.hash && compiled.mappings[direction].definitionHash == stream.compiled.mappings[direction].definitionHash && options.Scope == stream.options.Scope {
		runtime.outputStream = stream.packageStream
	}
	return runtime
}

type evaluationBudget struct {
	stepLimit           int
	steps               int
	nextCancelCheck     int
	walkNodes           int
	limits              Limits
	hasReadOutputStream bool
}

const (
	cancellationCheckInterval = 32
	evaluationEntrySteps      = 8
)

func (state *evaluation) checkCancellationOnNextStep() {
	if state.budget != nil {
		state.budget.nextCancelCheck = 0
	} else if state.control != nil {
		state.control.budget.nextCancelCheck = 0
	}
}

func (state *evaluation) advance() error {
	budget := state.budget
	if budget == nil && state.control != nil {
		budget = &state.control.budget
		state.budget = budget
		if state.valueReader == nil {
			state.valueReader = &state.control.reader
		}
	}
	steps := budget.steps + 1
	budget.debitSteps(steps, 1)
	stepLimit := budget.stepLimit
	if stepLimit == 0 {
		stepLimit = budget.limits.Nodes
	}
	if steps > stepLimit {
		return resourceFailure("evaluation", "steps", stepLimit, steps)
	}
	if steps < budget.nextCancelCheck {
		return nil
	}
	interval := cancellationCheckInterval
	if steps < evaluationEntrySteps {
		interval = 1
	}
	budget.nextCancelCheck = steps + interval
	return state.ctx.Err()
}

func (budget *evaluationBudget) debitSteps(steps, count int) {
	budget.steps = steps
}

func (budget *evaluationBudget) prechargeStraightLine(count int) bool {
	stepLimit := budget.stepLimit
	if stepLimit == 0 {
		stepLimit = budget.limits.Nodes
	}
	if count > stepLimit-budget.steps || count >= budget.nextCancelCheck-budget.steps {
		return false
	}
	budget.debitSteps(budget.steps+count, count)
	return true
}

// --- evaluation_state.go ---

func (compiled *Compiled) FinishEvents(ctx context.Context, options EvaluationContext) ([]Value, error) {
	return compiled.finishEvents(ctx, EncodeEvent, options)
}

// FinishInputEvents validates EOF for the source stream owned by DecodeFrame.
// An explicit WireStreamValidation instead finishes through its own Finish.
func (compiled *Compiled) FinishInputEvents(ctx context.Context, options EvaluationContext) error {
	return compiled.finishInputEvents(ctx, DecodeEvent, options)
}

func (compiled *Compiled) finishInputEvents(ctx context.Context, direction Direction, options EvaluationContext) error {
	if compiled.wireContracts[direction].packageStream == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if options.State == nil {
		return fmt.Errorf("source stream finalization requires its EvaluationState")
	}
	key := sourceStreamKey{executionStateKey: executionStateKey{compiled: compiled, direction: direction}, scope: options.Scope}
	validator := options.State.sourceStreams[key]
	if validator == nil {
		var err error
		validator, err = compiled.newWireStreamValidation(direction, options.Scope)
		if err != nil {
			return err
		}
	}
	return compiled.runtimeError(direction, validator.Finish())
}

func (compiled *Compiled) finishEvents(ctx context.Context, direction Direction, options EvaluationContext) ([]Value, error) {
	if options.State == nil {
		return nil, nil
	}
	return compiled.finishPackageEvents(ctx, direction, options)
}

type executionStateKey struct {
	compiled  *Compiled
	direction Direction
}

type sourceStreamKey struct {
	executionStateKey
	scope Scope
}

// EvaluationState owns declarative execution state for one stream/session. It is not
// shared across requests or goroutines and is inaccessible to expressions.
type EvaluationState struct {
	vmArena           *streamVMArena
	retention         streamReservation
	packageStates     map[executionStateKey]*packageStreamState
	packageStateItems int
	packageStateBytes int
	sourceStreams     map[sourceStreamKey]*WireStreamValidation
}

// NewEvaluationState creates independent stream state. Declarative expressions
// remain immutable; association and terminal validation belong to EventReplay.
func NewEvaluationState() *EvaluationState {
	return &EvaluationState{vmArena: new(streamVMArena)}
}

// --- input_view.go ---

const maxIndexedRootFields = 128

type wirePrimeScratch struct {
	meter   valueTokenMeter
	forward wireForwardCheck
	parts   jsonOutputParts
	index   wireInputIndexer
}

var wirePrimePool = sync.Pool{New: func() any { return new(wirePrimeScratch) }}

type wireInputIndexer struct {
	raw          string
	minimum      int
	ends         map[*byte]int
	root         objectFieldBuilder
	key          string
	rootValid    bool
	rootClean    bool
	cleanStrings []string
}

func (index *wireInputIndexer) add(start, end int, rootMember bool) {
	if rootMember && index.rootValid {
		if len(index.root.mapped) == maxIndexedRootFields {
			index.rootValid = false
		} else {
			index.root.addField(objectField{index.key, Value{raw: index.raw[start:end]}})
		}
	}
	if index.minimum > 0 && end-start >= index.minimum && len(index.ends) < valueIndexEntries {
		if index.ends == nil {
			index.ends = make(map[*byte]int)
		}
		index.ends[spanIdentity(index.raw[start:end]).data] = end - start
	}
}

// inputView belongs to one immutable input invocation. Validation borrows small
// selections; mapping detaches them before they can become retained core values.
// Only readers and successful root checks are shared, never stream state.
type inputView struct {
	value                Value
	context              Value
	owned                valueReader
	borrowed             valueReader
	objects              planObjectReader
	rootLimits           Limits
	hasRootCheck         bool
	rootUTF8             bool
	validator            *specWireValidator
	direction            Direction
	specLimits           Limits
	checkedShape         *wireSchemaPlan
	shapeLimits          Limits
	sourceReceipt        sourceFrameReceipt
	continuation         *continuationInput
	continuationChecked  bool
	continuationCompiled *Compiled
	trace                *MaterializationTrace
	traceRegion          EngineRegion
}

func newInputView(value Value) *inputView {
	view := new(inputView)
	view.bind(value)
	return view
}

func (view *inputView) bind(value Value) {
	*view = inputView{value: value, owned: *requestValueReader(value)}
	view.borrowed = view.owned
	view.borrowed.minimumSharedBytes = 0
	view.borrowed.isBorrowed = true
	view.objects.root = spanIdentity(value.raw)
}

func (view *inputView) owns(value Value) bool {
	return view != nil && spanIdentity(view.value.raw) == spanIdentity(value.raw)
}

func (view *inputView) frameReceipt() *sourceFrameReceipt {
	if view == nil || view.sourceReceipt.compiled == nil {
		return nil
	}
	return &view.sourceReceipt
}

func (view *inputView) observe(ctx context.Context, direction Direction, stage string) {
	if view == nil {
		return
	}
	trace, _ := ctx.Value(materializationTraceKey{}).(*MaterializationTrace)
	view.trace, view.traceRegion = trace, EngineRegion{Direction: direction, Stage: stage}
	view.owned.trace, view.owned.region = view.trace, view.traceRegion
	view.borrowed.trace, view.borrowed.region = view.trace, view.traceRegion
}

func (view *inputView) objectReader() *planObjectReader {
	if !view.value.IsObject() {
		return nil
	}
	return &view.objects
}

func (options EvaluationContext) withInputView(value Value) EvaluationContext {
	if !options.inputView.owns(value) {
		options.inputView = newInputView(value)
	}
	return options
}

func (options EvaluationContext) withSourceFrameView(frame Value) (EvaluationContext, error) {
	metadata, err := EncodeValue(options.Values)
	if err != nil {
		return options, err
	}
	view := options.inputView
	// Validation receipts belong to both the immutable body and its carrier
	// metadata. Rebinding metadata must not reuse a previous frame's proof.
	if !view.owns(frame) || view.context != metadata {
		if view == nil && options.streamInput != nil {
			view = options.streamInput
			view.bind(frame)
		} else {
			view = newInputView(frame)
		}
		view.context = metadata
		options.inputView = view
	}
	return options, nil
}

func (options EvaluationContext) borrowStreamInput() (EvaluationContext, *streamVMArena) {
	if options.State == nil || options.inputView != nil || options.streamInput != nil {
		return options, nil
	}
	arena := options.State.vmArena
	if arena == nil || !arena.inputBusy.TryLock() {
		return options, nil
	}
	options.streamInput = &arena.input
	return options, arena
}

func releaseStreamInput(arena *streamVMArena) {
	if arena != nil {
		arena.input = inputView{}
		arena.inputBusy.Unlock()
	}
}

func (view *inputView) checkResources(ctx context.Context, value Value, limits Limits, domain string) error {
	if view == nil {
		return checkResourceValue(value, limits, domain)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	isRoot := view.owns(value)
	if isRoot && view.hasRootCheck && view.rootLimits == limits {
		return nil
	}
	if err := checkResourceValueObserved(value, limits, domain, view.trace, view.traceRegion); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if isRoot {
		view.rootLimits, view.hasRootCheck = limits, true
	}
	return nil
}

func (view *inputView) primeWireShape(ctx context.Context, schema *wireSchemaPlan, limits Limits) {
	if view.value.Len() < requestViewMinBytes {
		return
	}
	view.primeWireShapeAny(ctx, schema, limits, true)
}

func (view *inputView) primeWireShapeAny(ctx context.Context, schema *wireSchemaPlan, limits Limits, recordRegion bool) {
	if schema == nil || view.hasRootCheck || view.value.Len() == 0 || view.value.Len() > limits.BufferBytes || ctx.Err() != nil {
		return
	}
	minBytes := 0
	if view.owned.index != nil {
		minBytes = view.owned.minimumSharedBytes
	}
	scratch := wirePrimePool.Get().(*wirePrimeScratch)
	scratch.index = wireInputIndexer{raw: view.value.raw, minimum: minBytes, rootValid: view.value.IsObject(), rootClean: view.trace == nil}
	scratch.meter = valueTokenMeter{limits: limits, domain: "wire"}
	scratch.forward = wireForwardCheck{schema: schema, traversal: wireSchemaTraversal{ctx: ctx}, valid: true}
	scratch.parts = jsonOutputParts{meter: &scratch.meter, forward: &scratch.forward, trace: view.trace, region: view.traceRegion}
	scratch.parts.scanSpan(scratch.index.raw, schema, &scratch.index)
	meterErr := scratch.parts.meterErr
	meterNodes := scratch.meter.nodes
	meterDepth := scratch.meter.maxDepth
	valid := scratch.forward.valid
	ends := scratch.index.ends
	rootClean := scratch.index.rootClean && valid && meterErr == nil && ctx.Err() == nil
	var cleanStrings []string
	if meterErr == nil && ctx.Err() == nil && len(scratch.index.cleanStrings) != 0 {
		cleanStrings = scratch.index.cleanStrings
	}
	var rootFields *objectFieldView
	if meterErr == nil && ctx.Err() == nil && scratch.index.rootValid && view.objects.fields == nil {
		rootFields = scratch.index.root.finish()
	}
	*scratch = wirePrimeScratch{}
	wirePrimePool.Put(scratch)
	if meterErr != nil || ctx.Err() != nil {
		return
	}
	view.rootLimits, view.hasRootCheck = limits, true
	if shared := view.owned.index; shared != nil {
		shared.once.Do(func() { shared.ends = ends })
	}
	if rootFields != nil && view.objects.fields == nil {
		view.objects.fields = rootFields
	}
	if owner := documentMetricsOwner(ctx); owner != nil && (rootClean || len(cleanStrings) != 0) {
		owner.mu.Lock()
		for _, span := range cleanStrings {
			val := Value{raw: span}
			owner.cache.store(val, semanticValueEntry{
				metrics:       semanticMetrics{bytes: len(span), nodes: 1, depth: 0},
				hasMetrics:    true,
				normalized:    val,
				hasNormalized: true,
				stable:        true,
			})
		}
		if rootClean && len(view.value.raw) >= semanticCacheMinBytes {
			owner.cache.store(view.value, semanticValueEntry{
				metrics:       semanticMetrics{bytes: len(view.value.raw), nodes: meterNodes, depth: meterDepth},
				hasMetrics:    true,
				normalized:    view.value,
				hasNormalized: true,
				stable:        true,
			})
		}
		owner.mu.Unlock()
	}
	if valid {
		view.checkedShape, view.shapeLimits, view.rootUTF8 = schema, limits, true
		if recordRegion {
		}
	}
}

func (compiled *Compiled) validateWireInputView(ctx context.Context, direction Direction, view *inputView, limits Limits, contract compiledWireContract) error {
	validator := contract.contextValidator.(*specWireValidator)
	scope, receipt := compiled.prepareWireValidation(ctx, direction, view, limits, validator)
	err := validator.validateInputView(ctx, direction, view, limits)
	if err == nil {
		scope.rememberSpec(receipt)
		if view.checkedShape != nil && view.shapeLimits == limits {
			scope.rememberRoot(spanIdentity(view.value.raw), limits, view.rootUTF8, view)
		}
	}
	return compiled.runtimeError(direction, err)
}

// --- resource_budget.go ---

const (
	// DefaultRequestBodyBytes is the request transport default, independent of
	// response frames, definition files and internal semantic representations.
	DefaultRequestBodyBytes      = 32 << 20
	semanticByteMultiplier       = 8
	semanticNodeMultiplier       = 16
	semanticDepthMultiplier      = 4
	plannedRequestEncodeMinBytes = 64 << 10
)

type requestBudgetKey struct{}

// WithRequestBodyLimit pins a validated request limit for the complete call.
// The value is inaccessible to authored mappings and survives nested replays.
func WithRequestBodyLimit(ctx context.Context, bytes int64) (context.Context, error) {
	if _, pinned := ctx.Value(requestBudgetKey{}).(int); pinned {
		return ctx, nil
	}
	if err := ValidateRequestBodyLimit(bytes); err != nil {
		return nil, err
	}
	return context.WithValue(ctx, requestBudgetKey{}, int(bytes)), nil
}

// AnnotateResourceError locates resource failures outside compiled mappings.
func AnnotateResourceError(err error, identity Identity, direction Direction, stage string) error {
	return resourceIssue(err, identity, direction, stage)
}

// CheckRequestBody checks the final wire after authored mappings and carriers.
func (compiled *Compiled) CheckRequestBody(ctx context.Context, value Value) error {
	return resourceIssue(checkResourceValue(value, compiled.RequestLimits(ctx), "request_wire"), compiled.identity, EncodeRequest, "encode.request")
}

// RequestBodyLimit returns the pinned transport limit or the library default.
func RequestBodyLimit(ctx context.Context) int {
	if limit, ok := ctx.Value(requestBudgetKey{}).(int); ok {
		return limit
	}
	return DefaultRequestBodyBytes
}

// ResourceLimitError reports counts only; it never embeds user payloads.
type ResourceLimitError struct {
	Domain   string
	Metric   string
	Limit    int
	Observed int
	Path     string
}

func (failure *ResourceLimitError) Error() string {
	return fmt.Sprintf("%s resource limit exceeded: %s observed %d, limit %d", failure.Domain, failure.Metric, failure.Observed, failure.Limit)
}

func resourceFailure(domain, metric string, limit, observed int) error {
	return &ResourceLimitError{Domain: domain, Metric: metric, Limit: limit, Observed: observed, Path: "/"}
}

func semanticLimits(wire Limits) Limits {
	// Compiler limits are validated against finite engine maxima. Request bytes
	// are checked before entering the context, so these products cannot overflow.
	wire.BufferBytes *= semanticByteMultiplier
	wire.Nodes *= semanticNodeMultiplier
	wire.Depth *= semanticDepthMultiplier
	return wire
}

func requestLimits(ctx context.Context, base Limits, explicit bool) Limits {
	bytes := RequestBodyLimit(ctx)
	if explicit {
		bytes = min(bytes, base.BufferBytes)
	}
	base.BufferBytes = bytes
	return base
}

func isRequestDirection(direction Direction) bool {
	return direction == DecodeRequest || direction == EncodeRequest
}
func isDecodeDirection(direction Direction) bool {
	return direction == DecodeRequest || direction == DecodeResponse || direction == DecodeEvent || direction == DecodeClientEvent
}

func (compiled *Compiled) wireLimits(ctx context.Context, direction Direction) Limits {
	if isRequestDirection(direction) {
		return requestLimits(ctx, compiled.limits, compiled.explicitLimits)
	}
	return compiled.limits
}

// RequestLimits describes the actual request boundary, including an authored cap.
func (compiled *Compiled) RequestLimits(ctx context.Context) Limits {
	return compiled.wireLimits(ctx, DecodeRequest)
}

func (compiled *Compiled) mappingLimits(ctx context.Context, direction Direction) (Limits, Limits, Limits) {
	wire := compiled.wireLimits(ctx, direction)
	work := semanticLimits(wire)
	if direction == EncodeRequest {
		// A smaller target must be allowed to shrink a valid source document.
		work = semanticLimits(requestLimits(ctx, DefaultLimits(), false))
	}
	if isDecodeDirection(direction) {
		return wire, work, work
	}
	return work, wire, work
}

func (c *CompiledConversion) phaseLimits(ctx context.Context, phase ConversionPhase) Limits {
	wire := c.limits
	if phase == ConversionIngress || phase == ConversionRequest {
		wire = requestLimits(ctx, wire, c.Policy.Limits != nil)
	}
	if phase == ConversionWire {
		return wire
	}
	return semanticLimits(wire)
}

func checkResourceValue(value Value, limits Limits, domain string) error {
	err := checkValueLimits(value, limits)
	if err == nil {
		return nil
	}
	var failure *ResourceLimitError
	if errors.As(err, &failure) {
		copy := *failure
		copy.Domain = domain
		return &copy
	}
	return err
}

func checkResourceValueObserved(value Value, limits Limits, domain string, trace *MaterializationTrace, region EngineRegion) error {
	if trace == nil {
		return checkResourceValue(value, limits, domain)
	}
	if value.Len() > limits.BufferBytes {
		return resourceFailure(domain, "bytes", limits.BufferBytes, value.Len())
	}
	meter := valueTokenMeter{limits: limits, domain: domain}
	return meter.scanObserved(value.raw, trace, region)
}

// checkSemanticValue bounds the serialization before making a JSON copy.
func checkSemanticValue(value any, limits Limits) error {
	_, err := measureSemanticValue(value, limits)
	return err
}

type semanticSize struct {
	semanticMetrics
	cache       *semanticCache
	maxRawBytes int
	hasMetrics  bool
}

// Only a complete successful generated walk can prove another budget fits.
// Failed or unsupported walks retain their original mapping error path.
func (size semanticSize) fits(limits Limits) bool {
	return size.hasMetrics && size.bytes <= limits.BufferBytes && size.nodes <= limits.Nodes && size.depth <= min(limits.Depth, typedMeterTraversalDepth)
}

func measureSemanticValue(value any, limits Limits) (semanticSize, error) {
	return measureSemanticValueWithCache(value, limits, nil)
}

func measureSemanticValueWithCache(value any, limits Limits, cacheLimits *Limits) (semanticSize, error) {
	fast := typedMeter{limits: limits}
	if cacheLimits != nil {
		fast.cacheLimits, fast.shouldCache = *cacheLimits, true
	}
	if ok, supported := fast.visitGeneratedSemantic(value); supported && ok && fast.fits() {
		return semanticSize{semanticMetrics: semanticMetrics{bytes: fast.bytes, nodes: fast.nodes, depth: fast.maxDepth}, cache: fast.cache, maxRawBytes: fast.maxRawBytes, hasMetrics: true}, nil
	}
	// The reflective failure path preserves the previous error precedence and
	// observed counts, including map traversal and unsupported/cyclic values.
	meter := typedMeter{limits: limits}
	if fits, supported := meter.visitReflectiveSemantic(value); supported {
		if fits && meter.fits() {
			return semanticSize{semanticMetrics: semanticMetrics{bytes: meter.bytes}, maxRawBytes: meter.maxRawBytes}, nil
		}
		if err := meter.resourceError(); err != nil {
			return semanticSize{}, err
		}
	}
	// Invalid/unsupported Go values still use the encoder's precise error.
	encoded, err := EncodeValue(value)
	if err != nil {
		return semanticSize{}, err
	}
	return semanticSize{semanticMetrics: semanticMetrics{bytes: encoded.Len()}, maxRawBytes: encoded.Len()}, checkResourceValue(encoded, limits, "semantic")
}

// EncodeSemantic checks trusted semantic values before allocating their JSON form.
func EncodeSemantic(ctx context.Context, direction Direction, value any) (Value, error) {
	limits := DefaultLimits()
	if isRequestDirection(direction) {
		limits = requestLimits(ctx, limits, false)
	}
	return encodeSemanticWithin(value, semanticLimits(limits))
}

func resourceIssue(err error, identity Identity, direction Direction, stage string) error {
	var failure *ResourceLimitError
	if !errors.As(err, &failure) {
		return err
	}
	var existing *ConversionError
	if errors.As(err, &existing) {
		for _, issue := range existing.Issues {
			if issue.Code == LimitExceeded {
				return err
			}
		}
	}
	return &ConversionError{Cause: err, Issues: []ConversionIssue{{Code: LimitExceeded, Severity: SeverityError, Protocol: identity, Direction: direction, Stage: stage, Path: failure.Path, Reason: failure.Error(), Suggestion: "Review the effective resource budget and mapping expansion."}}}
}

func (c *CompiledConversion) ruleLimits(ctx context.Context, phase ConversionPhase, route ConversionContext) Limits {
	if phase == ConversionWire && !route.ResponseWire {
		return requestLimits(ctx, c.limits, c.Policy.Limits != nil)
	}
	return c.phaseLimits(ctx, phase)
}

// PreviewEnvelopeLimit bounds the semantic input plus definition envelope.
func PreviewEnvelopeLimit(ctx context.Context) int {
	return RequestBodyLimit(ctx)*semanticByteMultiplier + DefaultLimits().BufferBytes
}

// nativeLimits validates source snapshots independently from a smaller target.
// The mapped/reconciled wire is checked against the target after edits.
func (compiled *Compiled) nativeLimits(ctx context.Context, direction Direction) Limits {
	if direction == EncodeRequest {
		return requestLimits(ctx, DefaultLimits(), false)
	}
	return compiled.wireLimits(ctx, direction)
}

func encodeSemanticWithin(value any, limits Limits) (Value, error) {
	size, err := measureSemanticValue(value, limits)
	if err != nil {
		return Value{}, err
	}
	if size.bytes < plannedRequestEncodeMinBytes {
		return EncodeValue(value)
	}
	// Build only after validation has bounded traversal and preserved the
	// encoder's errors. Large request snapshots need no intermediate JSON copies.
	var output JSONOutput
	switch request := value.(type) {
	case *Request:
		output, err = readCoreRequestOutput(request, nil, nil)
	case Request:
		output, err = readCoreRequestOutput(&request, nil, nil)
	default:
		return EncodeValue(value)
	}
	if err != nil {
		return Value{}, err
	}
	return output.Encode(context.Background())
}

// ValidateRequestBodyLimit rejects configurations whose derived budgets overflow.
func ValidateRequestBodyLimit(bytes int64) error {
	if bytes <= 0 || bytes > int64((int(^uint(0)>>1)-DefaultLimits().BufferBytes)/semanticByteMultiplier) {
		return fmt.Errorf("request body limit must be positive and allow bounded semantic expansion")
	}
	return nil
}

// --- routing.go ---

type Binding struct {
	ProtocolID   string                 `json:"protocolId"`
	RevisionHash string                 `json:"revisionHash"`
	Capabilities CapabilitySet          `json:"capabilities"`
	Transports   []Transport            `json:"transports"`
	Operation    string                 `json:"operation,omitempty"`
	Reasoning    *ReasoningCapabilities `json:"reasoning,omitempty"`
	Wait         *JobWait               `json:"wait,omitempty"`
}

// JobWait explicitly opts a synchronous ingress into bounded async waiting.
// OnTimeout is cancel or continue and also governs disconnected waiters.
type JobWait struct {
	TimeoutMillis int    `json:"timeoutMillis"`
	OnTimeout     string `json:"onTimeout"`
}

// CheckBinding rejects a model promise that its pinned adapter cannot fulfill.
func CheckBinding(binding Binding, compiled *Compiled) []ConversionIssue {
	return checkBinding(binding, compiled, EncodeRequest, DecodeResponse, DecodeEvent)
}

// CheckIngressBinding constrains an explicitly selected group ingress.
func CheckIngressBinding(binding Binding, compiled *Compiled) []ConversionIssue {
	return checkBinding(binding, compiled, DecodeRequest, EncodeResponse, EncodeEvent)
}

func checkBindingContract(binding Binding, compiled *Compiled) []ConversionIssue {
	issue := bindingDiagnostic(compiled)
	if compiled == nil {
		issue.Code, issue.Reason = VerificationRequired, "binding references an inactive protocol"
		return []ConversionIssue{issue}
	}
	if binding.ProtocolID != compiled.Identity().DefinitionID || binding.RevisionHash != compiled.Hash() {
		issue.Code, issue.Reason = VerificationMismatch, "binding revision differs from the active protocol"
		return []ConversionIssue{issue}
	}
	if binding.Capabilities == nil || len(binding.Transports) == 0 {
		issue.Reason = "model capabilities and transports must be explicit"
		return []ConversionIssue{issue}
	}
	var issues []ConversionIssue
	if binding.Reasoning != nil {
		if err := binding.Reasoning.Validate(); err != nil {
			entry := issue
			entry.Path, entry.Reason = "/binding/reasoning", err.Error()
			issues = append(issues, entry)
		}
	}
	for _, capability := range sortedKeys(binding.Capabilities) {
		if !slices.Contains(CapabilityCatalog(), Capability(capability)) {
			entry := issue
			entry.Path, entry.Reason = "/binding/capabilities/"+string(capability), "unknown model capability"
			issues = append(issues, entry)
		} else if binding.Capabilities[Capability(capability)] && !compiled.capabilities[Capability(capability)] {
			entry := issue
			entry.Code, entry.Capability, entry.Reason = UnsupportedCapability, Capability(capability), "model binding exceeds protocol capabilities"
			issues = append(issues, entry)
		}
	}
	return issues
}

func bindingDiagnostic(compiled *Compiled) ConversionIssue {
	issue := ConversionIssue{Code: InvalidDefinition, Severity: SeverityError, Direction: EncodeRequest, Stage: "binding", Path: "/binding", Suggestion: "Select a verified revision and declare only the model's supported capabilities and transports."}
	if compiled != nil {
		issue.Protocol = compiled.Identity()
	}
	return issue
}

func checkBinding(binding Binding, compiled *Compiled, requestDirection, responseDirection, eventDirection Direction) []ConversionIssue {
	issues := checkBindingContract(binding, compiled)
	if len(issues) != 0 {
		return issues
	}
	issue := bindingDiagnostic(compiled)
	if !compiled.Supports(requestDirection) {
		issue.Reason = fmt.Sprintf("binding requires %s", requestDirection)
		return []ConversionIssue{issue}
	}
	// This package owns the immutable revision. Binding checks only inspect
	// metadata; copying schemas and task expressions adds no isolation here.
	operations := compiled.operations
	if binding.Wait != nil {
		operation := operations[binding.Operation]
		wait := binding.Wait
		if operation.Kind != "submit" || wait.TimeoutMillis <= 0 || wait.TimeoutMillis > DefaultSessionIdleMillis || (wait.OnTimeout != "cancel" && wait.OnTimeout != "continue") || (wait.OnTimeout == "cancel" && (operation.Task == nil || operation.Task.Cancel == "")) {
			issue.Reason = "async waiting requires an explicit submit operation, bounded timeout and supported cancel/continue policy"
			issues = append(issues, issue)
		}
	}
	for _, transport := range binding.Transports {
		required := []Direction{responseDirection}
		switch transport {
		case SSE, NDJSON:
			required = append(required, eventDirection)
		case WebSocket:
			clientDirection := EncodeUpstreamEvent
			if requestDirection == DecodeRequest {
				clientDirection = DecodeClientEvent
			}
			required = []Direction{clientDirection, eventDirection}
		}
		for _, direction := range required {
			if !compiled.Supports(direction) {
				entry := issue
				entry.Reason = fmt.Sprintf("%s binding requires %s", transport, direction)
				issues = append(issues, entry)
			}
		}
		hasTransport := false
		for _, operation := range operations {
			if operation.Transport == transport && operation.Kind != "models" && operation.Kind != "count_tokens" {
				hasTransport = true
			}
		}
		if !hasTransport {
			entry := issue
			entry.Reason = fmt.Sprintf("protocol has no %s generation operation", transport)
			issues = append(issues, entry)
		}
	}
	if binding.Operation != "" {
		if _, exists := operations[binding.Operation]; !exists {
			issue.Reason = "binding references an unknown operation"
			issues = append(issues, issue)
		}
	}
	return issues
}

// CheckClientEvent checks session commands against the fixed model contract.
// Configuring a session cannot enable tools/media excluded by the route binding.
func CheckClientEvent(event Event, compiled *Compiled, binding Binding, scope Scope) []ConversionIssue {
	return CheckEvent(event, bindingTarget(compiled, binding, EncodeUpstreamEvent, scope), compiled.limits)
}

// CheckRoute validates actual input against both model and adapter constraints.
// It does not change content or return a downgraded request.
func isCleanDefaultClientOutput(co *ClientOutput) bool {
	if co == nil {
		return true
	}
	if co.RequireContinuationState || co.IncludeUsage != nil || !co.RawStreamOptions.IsZero() {
		return false
	}
	if rs := co.ResponsesStorage; rs != nil && (rs.Requested || rs.Effective || rs.RequestedUnknown || rs.EffectiveUnknown) {
		return false
	}
	return true
}

func isCleanFastPathNodeMeta(n Node) bool {
	return len(n.Attributes) == 0 && len(n.Resources) == 0 && len(n.Cache) == 0 &&
		len(n.Metadata) == 0 && len(n.ReasoningContent) == 0 && n.ReasoningForm == ""
}

func isCleanFastPathRouteRequest(request *Request, compiled *Compiled, binding Binding) bool {
	if request == nil || request.nativeProof == nil || compiled == nil ||
		request.SchemaVersion != ProtocolCoreVersion || compiled.limits.Validate() != nil {
		return false
	}
	if !request.Parameters["outputConstraint"].IsZero() ||
		len(request.Tools) != 0 || !request.ToolChoice.IsZero() || request.Reasoning != nil ||
		len(request.Cache) != 0 || len(request.Resources) != 0 || !isCleanDefaultClientOutput(request.ClientOutput) {
		return false
	}
	if !compiled.mappings[EncodeRequest].capabilities[TextCapability] || !binding.Capabilities[TextCapability] {
		return false
	}
	if len(request.Content) > 0 && compiled.limits.Depth < 2 {
		return false
	}
	nodeCount := 0
	for i := range request.Content {
		m := &request.Content[i]
		nodeCount++
		if nodeCount > compiled.limits.Nodes || m.Kind != MessageNode || !isNonEmptyPlainString(m.Role.raw) ||
			!isCleanFastPathNodeMeta(*m) || len(m.Children) == 0 {
			return false
		}
		for j := range m.Children {
			c := &m.Children[j]
			nodeCount++
			if nodeCount > compiled.limits.Nodes || c.Kind != TextNode || !isCleanFastPathNodeMeta(*c) || len(c.Children) != 0 {
				return false
			}
		}
	}
	return true
}

func isCleanFastPathUsage(u *Usage, decCaps, bindCaps CapabilitySet) bool {
	if u == nil {
		return true
	}
	if !decCaps[UsageCapability] || !bindCaps[UsageCapability] || len(u.Details) != 0 || ValidateUsageArithmetic(u) != nil {
		return false
	}
	if u.Input != nil && u.Output != nil {
		if _, ok := safeAddNonNegativeInt64(u.Input.Count, u.Output.Count); !ok {
			return false
		}
	}
	for _, c := range []*Counter{u.Input, u.Output, u.Total, u.CacheRead, u.CacheCreation} {
		if c != nil && (c.Count < 0 || (c.Origin != ObservedCount && c.Origin != InferredCount)) {
			return false
		}
	}
	return true
}

func isCleanFastPathModelResponse(response *Response, compiled *Compiled, binding Binding) bool {
	if compiled == nil || compiled.limits.Validate() != nil ||
		response == nil || response.nativeProof == nil || !response.nativeProof.cleanSameProtoConv ||
		response.SchemaVersion != ProtocolCoreVersion || len(response.Metadata) != 0 || len(response.Content) != 1 {
		return false
	}
	decCaps := compiled.mappings[DecodeResponse].capabilities
	if !decCaps[TextCapability] || !binding.Capabilities[TextCapability] {
		return false
	}
	n := &response.Content[0]
	switch {
	case n.Kind == TextNode && isCleanFastPathNodeMeta(*n) && len(n.Children) == 0:
		if compiled.limits.Depth < 1 || compiled.limits.Nodes < 1 {
			return false
		}
	case n.Kind == MessageNode && isNonEmptyPlainString(n.Role.raw) && isCleanFastPathNodeMeta(*n) && len(n.Children) == 1:
		c := &n.Children[0]
		if c.Kind != TextNode || !isCleanFastPathNodeMeta(*c) || len(c.Children) != 0 ||
			compiled.limits.Depth < 2 || compiled.limits.Nodes < 2 {
			return false
		}
	default:
		return false
	}
	return isCleanFastPathUsage(response.Usage, decCaps, binding.Capabilities)
}

func CheckRoute(request *Request, compiled *Compiled, binding Binding, scope Scope, transport Transport) []ConversionIssue {
	if issues := checkRouteBinding(compiled, binding, transport); len(issues) != 0 {
		return issues
	}
	if isCleanFastPathRouteRequest(request, compiled, binding) {
		return nil
	}
	return CheckRequest(request, bindingTarget(compiled, binding, EncodeRequest, scope), compiled.limits)
}

func checkRouteBinding(compiled *Compiled, binding Binding, transport Transport) []ConversionIssue {
	if issues := CheckBinding(binding, compiled); len(issues) > 0 {
		return issues
	}
	if !slices.Contains(binding.Transports, transport) {
		return []ConversionIssue{{Code: UnsupportedCapability, Severity: SeverityError, Protocol: compiled.Identity(), Direction: EncodeRequest, Stage: "routing", Path: "/transport", Reason: "model binding does not support the requested transport", Suggestion: "Select a model binding that supports this operation."}}
	}
	return nil
}

// CheckModelResponse validates the actual upstream result against its model
// contract, including features implemented by the adapter but disabled here.
func CheckModelResponse(response *Response, compiled *Compiled, binding Binding, scope Scope) []ConversionIssue {
	if isCleanFastPathModelResponse(response, compiled, binding) {
		return nil
	}
	target := bindingTarget(compiled, binding, DecodeResponse, scope)
	target.Direction = EncodeResponse
	issues := CheckResponse(response, target, compiled.limits)
	if response != nil {
		issues = append(issues, providerUsageIssues(response.Usage, target, "/usage")...)
	}
	return upstreamBindingIssues(issues)
}

// CheckModelEvent applies the same model contract to each upstream event.
func CheckModelEvent(event Event, compiled *Compiled, binding Binding, scope Scope) []ConversionIssue {
	target := bindingTarget(compiled, binding, DecodeEvent, scope)
	target.Direction = EncodeEvent
	issues := CheckEvent(event, target, compiled.limits)
	issues = append(issues, providerUsageIssues(event.Usage, target, "/usage")...)
	if event.Response != nil {
		issues = append(issues, providerUsageIssues(event.Response.Usage, target, "/response/usage")...)
	}
	return upstreamBindingIssues(issues)
}

func providerUsageIssues(usage *Usage, target Target, base string) []ConversionIssue {
	if usage == nil {
		return nil
	}
	issues := []ConversionIssue{}
	check := func(name string, counter *Counter) {
		if counter != nil && counter.Origin == PlaceholderCount {
			issues = append(issues, ConversionIssue{Code: InvalidInput, Severity: SeverityError, Protocol: target.Protocol, Direction: target.Direction, Path: base + "/" + name, Reason: "client-only placeholders cannot be provider accounting observations"})
		}
	}
	check("input", usage.Input)
	check("output", usage.Output)
	check("total", usage.Total)
	check("cacheRead", usage.CacheRead)
	check("cacheCreation", usage.CacheCreation)
	for _, name := range sortedKeys(usage.Details) {
		counter := usage.Details[name]
		check("details/"+name, &counter)
	}
	return issues
}

func bindingTarget(compiled *Compiled, binding Binding, direction Direction, scope Scope) Target {
	capabilities := compiled.Capabilities(direction)
	for capability := range capabilities {
		capabilities[capability] = capabilities[capability] && binding.Capabilities[capability]
	}
	return Target{Protocol: compiled.Identity(), Direction: direction, Scope: scope, Capabilities: capabilities}
}

func upstreamBindingIssues(issues []ConversionIssue) []ConversionIssue {
	for index := range issues {
		issues[index].Code, issues[index].Stage = UpstreamContractViolation, "upstream_binding"
	}
	return issues
}

// HasScopedResources identifies requests requiring an unambiguous source
// account. Opaque nodes/tools also require account provenance before replay.
func HasScopedResources(request *Request) bool {
	return hasScopedRequestHeader(request) || hasScopedNodes(request.Content)
}

func hasScopedCaches(intents []CacheIntent) bool {
	for _, intent := range intents {
		if intent.Resource != nil {
			return true
		}
	}
	return false
}

func hasScopedRequestHeader(request *Request) bool {
	for _, tool := range request.Tools {
		if tool.Kind == ServerTool || tool.Kind == OpaqueTool || hasScopedCaches(tool.Cache) {
			return true
		}
	}
	return len(request.Resources) > 0 || hasScopedCaches(request.Cache)
}

func hasScopedItem(kind NodeKind, resources []Resource, cache []CacheIntent) bool {
	return kind == OpaqueNode || len(resources) != 0 || hasScopedCaches(cache)
}

func hasScopedNodes(nodes []Node) bool {
	for _, node := range nodes {
		if hasScopedItem(node.Kind, node.Resources, node.Cache) || hasScopedNodes(node.Children) || hasScopedNodes(node.ReasoningContent) {
			return true
		}
	}
	return false
}

// --- runtime_core.go ---

func (compiled *Compiled) encodeEventValue(ctx context.Context, direction Direction, event Event, options EvaluationContext) (Value, error) {
	return encodeCore(ctx, compiled, direction, &event, options)
}

func decodeCore[T any](ctx context.Context, compiled *Compiled, direction Direction, input Value, options EvaluationContext) (*T, error) {
	if compiled.mappings[direction].hasCoreOutputPlan {
		noteMaterialization(ctx, direction)
		return decodePlannedCore[T](ctx, compiled, direction, input, options)
	}
	return nil, compiled.rejectMissingMapping(ctx, direction)
}

func encodeCore[T any](ctx context.Context, compiled *Compiled, direction Direction, input *T, options EvaluationContext) (Value, error) {
	if compiled.mappings[direction].hasCoreInputPlan {
		noteMaterialization(ctx, direction)
		return encodePlannedCore(ctx, compiled, direction, input, options)
	}
	// Invalid semantic input keeps priority over a missing direction, without
	// materializing JSON for an operation that cannot execute.
	limits := DefaultLimits()
	if isRequestDirection(direction) {
		limits = requestLimits(ctx, limits, false)
	}
	if err := checkSemanticValue(input, semanticLimits(limits)); err != nil {
		return Value{}, err
	}
	return Value{}, compiled.rejectMissingMapping(ctx, direction)
}

func (compiled *Compiled) decodeEventValues(ctx context.Context, direction Direction, frame Value, options EvaluationContext) ([]Event, error) {
	if compiled.mappings[direction].hasCoreOutputPlan {
		noteMaterialization(ctx, direction)
		return decodePlannedEvents(ctx, compiled, direction, frame, options)
	}
	return nil, compiled.rejectMissingMapping(ctx, direction)
}

func (compiled *Compiled) rejectMissingMapping(ctx context.Context, direction Direction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return compiled.mappingError(direction, fmt.Errorf("direction is not implemented"))
}

// --- runtime_expression.go ---

type runtimeExpression struct {
	executable *documentExecutable
	root       uint32
	end        uint32
}

func (compiler *expressionCompiler) compileRuntimeExpression(plan *compiledOutputPlan) (runtimeExpression, error) {
	if plan == nil {
		return runtimeExpression{}, nil
	}
	if compiler.runtimePrograms == nil {
		compiler.runtimePrograms = newDocumentProgramBuilder()
	}
	root := uint32(len(compiler.runtimePrograms.bytecode.Entries))
	program, err := lowerAdmittedExpressionRootsInto([]*compiledOutputPlan{plan}, compiler.limits, compiler.runtimePrograms)
	if err != nil {
		return runtimeExpression{}, err
	}
	return runtimeExpression{executable: program.documentExecutable, root: root, end: uint32(len(program.bytecode.Entries))}, nil
}

func compileRuntimeExpression(plan *compiledOutputPlan, limits Limits) (runtimeExpression, error) {
	if plan == nil {
		return runtimeExpression{}, nil
	}
	program, err := lowerAdmittedDocument(plan, limits)
	if err != nil {
		return runtimeExpression{}, err
	}
	return bindRuntimeExpression(program.documentExecutable, 0), nil
}

func bindRuntimeExpression(program *documentExecutable, index int) runtimeExpression {
	if program == nil || index < 0 || index >= len(program.roots) || program.roots[index] == 0 {
		return runtimeExpression{}
	}
	root := program.roots[index]
	return runtimeExpression{executable: program, root: root}
}

func (expression runtimeExpression) path() string {
	if !expression.isBound() {
		return ""
	}
	return expression.executable.path(expression.root)
}

func (expression runtimeExpression) isBound() bool { return expression.root != 0 }

func (expression runtimeExpression) build(state evaluation) (plannedOutput, error) {
	return expression.executable.executeAddress(expression.root, state)
}

type evalBoolTypeError struct{ err error }

func (e evalBoolTypeError) Error() string { return e.err.Error() }
func (e evalBoolTypeError) Unwrap() error { return e.err }

// evalBool evaluates a boolean predicate without evalPool or heap-escaping
// caller evaluation structs on the common unobserved, zero-binding path.
func (expression runtimeExpression) evalBool(state evaluation) (bool, error) {
	return expression.evalBoolWithRuntime(nil, state)
}

func (expression runtimeExpression) evalBoolWithRuntime(rt *vmRuntime, state evaluation) (bool, error) {
	program := expression.executable
	root := expression.root
	if state.documentTrace == nil &&
		state.capture == nil && program.hasRootAddress(root) {
		count := int(program.bindingCount(root))
		if count <= len(state.bindings) || (len(state.bindings) == 0 && count <= 8) {
			var val vmVal
			var err error
			if rt != nil {
				val, err = program.execWithRuntime(rt, root, state)
			} else {
				val, err = program.execPooledRegisters(root, state)
			}
			if err != nil {
				return false, err
			}
			matched, typeErr := val.boolValue()
			if typeErr != nil {
				return false, evalBoolTypeError{err: typeErr}
			}
			return matched, nil
		}
	}
	output, err := expression.build(state)
	if err != nil {
		return false, err
	}
	matched, typeErr := readPlannedBoolean(output.output)
	if typeErr != nil {
		return false, evalBoolTypeError{err: typeErr}
	}
	return matched, nil
}

func (expression runtimeExpression) evaluate(state evaluation) (Value, error) {
	output, err := expression.build(state)
	if err != nil {
		return Value{}, err
	}
	return output.materializeWithin(state.ctx, state.cache)
}

func (expression runtimeExpression) rootObjectReads() int {
	return int(expression.executable.bytecode.Entries[expression.root].RootReads())
}

func (expression runtimeExpression) bindingSlots() int {
	if !expression.isBound() {
		return 0
	}
	return int(expression.executable.bindingCount(expression.root))
}

func (expression runtimeExpression) reads(from string) bool {
	if !expression.isBound() {
		return false
	}
	entries := expression.executable.bytecode.Entries[1:]
	if expression.end != 0 {
		entries = expression.executable.bytecode.Entries[expression.root:expression.end]
	}
	for _, operand := range entries {
		if expression.executable.operation(operand) == "read" && expression.executable.readSource(operand) == from {
			return true
		}
	}
	return false
}

type runtimeReadMask uint8

const (
	runtimeReadsClientOutput runtimeReadMask = 1 << iota
	runtimeReadsOperation
	runtimeReadsThinking
	runtimeReadsScope
	runtimeReadsOther
)

func (expression runtimeExpression) runtimeReads() runtimeReadMask {
	if !expression.isBound() {
		return 0
	}
	program := expression.executable
	end := expression.end
	if end == 0 {
		end = uint32(len(program.bytecode.Entries))
	}
	var mask runtimeReadMask
	for _, entry := range program.bytecode.Entries[expression.root:end] {
		if program.operation(entry) == "read" && program.readSource(entry) == "runtime" {
			pointer := program.unpack(entry).pointer
			if len(pointer) == 0 {
				return runtimeReadsOther
			}
			switch pointer[0] {
			case "clientOutput":
				mask |= runtimeReadsClientOutput
			case "operation":
				mask |= runtimeReadsOperation
			case "interleavedThinking":
				mask |= runtimeReadsThinking
			case "scope":
				mask |= runtimeReadsScope
			default:
				mask |= runtimeReadsOther
			}
		}
	}
	return mask
}

// --- runtime_schema.go ---

type runtimeValueSchema struct {
	schema *jsonschema.Schema
}

func compileValueSchema(schema *ValueSchema, limits Limits) (*runtimeValueSchema, error) {
	if schema == nil {
		return nil, nil
	}
	if err := validateSchema(schema, "/schema", 1, limits); err != nil {
		return nil, err
	}
	document, err := runtimeSchemaDocument(schema, func(value Value) (any, error) {
		return decodeSchemaValue(value, "/schema/enum", limits)
	})
	if err != nil {
		return nil, err
	}
	return compileRuntimeSchemaDocument(document)
}

func compileRuntimeSchemaDocument(document map[string]any) (*runtimeValueSchema, error) {
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	const location = "urn:elysia:runtime-schema"
	if err := compiler.AddResource(location, document); err != nil {
		return nil, err
	}
	compiled, err := compiler.Compile(location)
	if err != nil {
		return nil, err
	}
	return &runtimeValueSchema{schema: compiled}, nil
}

func runtimeSchemaDocument(schema *ValueSchema, decodeEnum func(Value) (any, error)) (map[string]any, error) {
	document := map[string]any{}
	if schema.Type != AnyType {
		document["type"] = string(schema.Type)
	}
	if len(schema.Enum) > 0 {
		values := make([]any, 0, len(schema.Enum))
		for _, value := range schema.Enum {
			decoded, err := decodeEnum(value)
			if err != nil {
				return nil, err
			}
			// Our authoring subset permits repeated enum values, whereas the
			// standard metaschema requires a unique array. Deduplicate exactly.
			duplicate := false
			for _, previous := range values {
				if equalJSON(previous, decoded) {
					duplicate = true
					break
				}
			}
			if !duplicate {
				values = append(values, decoded)
			}
		}
		document["enum"] = values
	}
	if schema.Type == ObjectType {
		document["additionalProperties"] = schema.AllowUnknown
		properties := map[string]any{}
		for _, key := range sortedKeys(schema.Properties) {
			child := schema.Properties[key]
			property, err := runtimeSchemaDocument(&child, decodeEnum)
			if err != nil {
				return nil, err
			}
			properties[key] = property
		}
		document["properties"] = properties
		if len(schema.Required) > 0 {
			required := make([]any, len(schema.Required))
			for i, key := range schema.Required {
				required[i] = key
			}
			document["required"] = required
		}
	}
	if schema.Type == ArrayType && schema.Items != nil {
		items, err := runtimeSchemaDocument(schema.Items, decodeEnum)
		if err != nil {
			return nil, err
		}
		document["items"] = items
	}
	// Nullable bypasses *all* constraints in the gateway subset, including enum.
	if schema.Nullable {
		return map[string]any{"anyOf": []any{map[string]any{"type": "null"}, document}}, nil
	}
	return document, nil
}

func (schema *runtimeValueSchema) validate(value Value, path string, limits Limits) error {
	if schema == nil {
		return nil
	}
	if value.IsZero() {
		return fmt.Errorf("%s is missing", path)
	}
	decoded, err := decodeSchemaValue(value, path, limits)
	if err != nil {
		return err
	}
	return schema.validateDecoded(decoded, path)
}

func (schema *runtimeValueSchema) validateDecoded(decoded any, path string) error {
	if err := schema.schema.Validate(decoded); err != nil {
		location := path
		var validation *jsonschema.ValidationError
		if errors.As(err, &validation) {
			for len(validation.Causes) > 0 {
				validation = validation.Causes[0]
			}
			for _, key := range validation.InstanceLocation {
				location += "/" + escapePointer(key)
			}
		}
		return locateMappingError(location, fmt.Errorf("%s: %w", path, err))
	}
	return nil
}

// Standalone compilation is used by compile-time literal checks. Requests reuse
// the validators stored in the compiled revision.
func checkValueSchema(value Value, schema *ValueSchema, path string, depth int, limits Limits) error {
	if schema == nil {
		return nil
	}
	if depth > limits.Depth {
		return fmt.Errorf("%s exceeds value depth limit", path)
	}
	compiled, err := compileValueSchema(schema, limits)
	if err != nil {
		return err
	}
	return compiled.validate(value, path, limits)
}

var schemaJSON = sonic.Config{UseNumber: true}.Froze()

func decodeSchemaValue(value Value, path string, limits Limits) (any, error) {
	// Bound the entire value before materializing an interface tree, including
	// unconstrained/unknown descendants that the old walker could skip.
	if err := checkValueLimits(value, limits); err != nil {
		return nil, err
	}
	return decodeSchemaJSON(value, path)
}

func decodeSchemaJSON(value Value, path string) (any, error) {
	var decoded any
	raw := value.raw
	// Value accepts the standard decoder's invalid-UTF-8 replacement behavior.
	// Normalize only the temporary validation view, never the stored wire bytes.
	if !utf8.ValidString(raw) {
		raw = string([]rune(raw))
	}
	if err := schemaJSON.UnmarshalFromString(raw, &decoded); err != nil {
		return nil, err
	}
	if location, exceeded := schemaNumberLimitPath(decoded); exceeded {
		for _, key := range location {
			path += "/" + escapePointer(key)
		}
		return nil, fmt.Errorf("%s exceeds schema numeric conversion limit", path)
	}
	return decoded, nil
}

// The library uses big.Rat for integer/enum comparisons. Check decimal work
// before invoking it: a short exponent must not trigger unbounded allocation.
// This does not constrain native Value storage or schema-free mapping paths.
func schemaNumberLimitPath(value any) ([]string, bool) {
	switch value := value.(type) {
	case json.Number:
		text := string(value)
		bounded := len(text) <= maxNumericConversionDigits
		if index := strings.IndexAny(text, "eE"); index >= 0 {
			exponent, err := strconv.Atoi(text[index+1:])
			bounded = bounded && err == nil && exponent >= -maxNumericConversionDigits && exponent <= maxNumericConversionDigits
		}
		if !bounded {
			return nil, true
		}
	case map[string]any:
		for key, child := range value {
			if location, exceeded := schemaNumberLimitPath(child); exceeded {
				return append([]string{key}, location...), true
			}
		}
	case []any:
		for i, child := range value {
			if location, exceeded := schemaNumberLimitPath(child); exceeded {
				return append([]string{strconv.Itoa(i)}, location...), true
			}
		}
	}
	return nil, false
}

// --- source_prelude.go ---

type ProtocolSourceFrameMatch struct {
	Schema ValueSchema `json:"schema"`
	When   *Expression `json:"when,omitempty"`
}

// ProtocolSourcePrelude permits one opening frame to be corrected from the next.
// When and Set read the next frame as input and the retained first frame as root.
type ProtocolSourcePrelude struct {
	First  ProtocolSourceFrameMatch `json:"first"`
	Next   ProtocolSourceFrameMatch `json:"next"`
	When   Expression               `json:"when"`
	Set    []ProtocolSourceUpdate   `json:"set"`
	Reason string                   `json:"reason"`
}

// ProtocolSourceUpdate replaces one existing field from the original frame pair.
// Declaration order determines diagnostic order; updates cannot overlap.
type ProtocolSourceUpdate struct {
	Path  string     `json:"path"`
	Value Expression `json:"value"`
}

type compiledSourceUpdate struct {
	path    string
	pointer []string
	value   runtimeExpression
}

type compiledSourceFrameMatch struct {
	schema *wireSchemaPlan
	when   runtimeExpression
}

type sourcePreludeOptions struct {
	Source       Identity              `json:"source"`
	DecoderHash  string                `json:"decoderHash"`
	Limits       Limits                `json:"limits"`
	Prelude      ProtocolSourcePrelude `json:"prelude"`
	Expressions  map[string]Expression `json:"expressions,omitempty"`
	first, next  compiledSourceFrameMatch
	when         runtimeExpression
	updates      []compiledSourceUpdate
	bindingSlots int
}

func (compiled *Compiled) compileSourcePrelude(declaration ProtocolConversionDefault, compiler *expressionCompiler) (ConversionRule, error) {
	if declaration.Phase != ConversionSourceEvent || declaration.Use != "" || declaration.Recovery != nil || declaration.StreamDisposition != nil || declaration.Prelude != nil || declaration.Steps != nil || declaration.Auxiliary != nil || declaration.Control != nil || declaration.Collection || declaration.FrameUsage {
		return ConversionRule{}, fmt.Errorf("sourcePrelude requires a standalone source_event rule")
	}
	options := sourcePreludeOptions{Source: compiled.identity, DecoderHash: compiled.mappings[DecodeEvent].definitionHash, Limits: compiled.limits, Prelude: *declaration.SourcePrelude}
	previous := compiler.mappingReferences
	compiler.mappingReferences = map[string]Expression{}
	err := options.compile(compiler)
	options.Expressions = compiler.mappingReferences
	compiler.mappingReferences = previous
	if err != nil {
		return ConversionRule{}, err
	}
	value, err := EncodeValue(options)
	if err != nil {
		return ConversionRule{}, err
	}
	rule := ConversionRule{ID: declaration.ID, Order: declaration.Order, Enabled: declaration.Enabled, Phase: declaration.Phase, Match: declaration.Match, Action: "source_prelude", Value: value}
	if err := validateSourcePreludeRule(rule); err != nil {
		return ConversionRule{}, err
	}
	fingerprint, err := conversionRuleFingerprint(rule)
	if err != nil {
		return ConversionRule{}, err
	}
	rule.preparedOption = &preparedConversionOption{phase: rule.Phase, limits: compiler.limits, declarationHash: fingerprint, option: conversionOption{raw: value, value: options}}
	return rule, nil
}

func validateSourcePreludeRule(rule ConversionRule) error {
	if rule.Phase != ConversionSourceEvent || rule.Expression != nil || rule.Path != "" || rule.Match.NodeKind != "" || rule.Match.Path != "" || rule.Match.Present != nil {
		return fmt.Errorf("source_prelude requires a complete source rule with route conditions only")
	}
	return nil
}

func compileSourcePreludeOption(rule ConversionRule, limits Limits) (conversionOption, error) {
	if err := validateSourcePreludeRule(rule); err != nil {
		return conversionOption{}, err
	}
	if prepared := rule.preparedOption; prepared != nil && prepared.phase == rule.Phase && prepared.limits == limits && prepared.option.raw == rule.Value {
		fingerprint, err := conversionRuleFingerprint(rule)
		if err != nil {
			return conversionOption{}, err
		}
		if fingerprint == prepared.declarationHash {
			return prepared.option, nil
		}
	}
	var options sourcePreludeOptions
	if err := decodeContract(rule.Value.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	if err := options.Limits.Validate(); err != nil {
		return conversionOption{}, err
	}
	compiler := newExpressionCompiler(intersectControlLimits(limits, options.Limits), options.Expressions)
	if err := options.compile(compiler); err != nil {
		return conversionOption{}, err
	}
	for name := range options.Expressions {
		if !compiler.used[name] {
			return conversionOption{}, fmt.Errorf("source prelude expression %q is unreachable", name)
		}
	}
	compiler.releaseGraph()
	return conversionOption{raw: rule.Value, value: options}, nil
}

func (options *sourcePreludeOptions) compile(compiler *expressionCompiler) error {
	if options.Source.DefinitionID == "" || options.DecoderHash == "" || strings.TrimSpace(options.Prelude.Reason) == "" || len(options.Prelude.Set) == 0 || len(options.Prelude.Set) > compiler.limits.Mutations {
		return fmt.Errorf("sourcePrelude requires a pinned source decoder, bounded updates and an explicit reason")
	}
	var err error
	options.first, err = compileSourceFrameMatch(options.Prelude.First, compiler, "/sourcePrelude/first")
	if err != nil {
		return err
	}
	options.next, err = compileSourceFrameMatch(options.Prelude.Next, compiler, "/sourcePrelude/next")
	if err != nil {
		return err
	}
	options.when, err = compileSourcePreludeExpression(options.Prelude.When, compiler, "/sourcePrelude/when", true)
	if err != nil {
		return err
	}
	options.updates = make([]compiledSourceUpdate, 0, len(options.Prelude.Set))
	options.bindingSlots = options.when.bindingSlots()
	for _, match := range []compiledSourceFrameMatch{options.first, options.next} {
		options.bindingSlots = max(options.bindingSlots, match.when.bindingSlots())
	}
	for _, update := range options.Prelude.Set {
		pointer, err := parsePointer(update.Path)
		if err != nil || len(pointer) == 0 {
			return fmt.Errorf("sourcePrelude updates require non-root JSON pointers")
		}
		for _, previous := range options.updates {
			if update.Path == previous.path || strings.HasPrefix(update.Path, previous.path+"/") || strings.HasPrefix(previous.path, update.Path+"/") {
				return fmt.Errorf("sourcePrelude updates cannot overlap")
			}
		}
		plan, err := compileSourcePreludeExpression(update.Value, compiler, "/sourcePrelude/set"+update.Path, false)
		if err != nil {
			return err
		}
		options.updates = append(options.updates, compiledSourceUpdate{path: update.Path, pointer: pointer, value: plan})
		options.bindingSlots = max(options.bindingSlots, plan.bindingSlots())
	}
	return nil
}

func compileSourceFrameMatch(declaration ProtocolSourceFrameMatch, compiler *expressionCompiler, path string) (compiledSourceFrameMatch, error) {
	if declaration.Schema.Type != ObjectType {
		return compiledSourceFrameMatch{}, fmt.Errorf("%s/schema: a source prelude matches object frames", path)
	}
	schema, err := compiler.compileWireSchemaPlan(&declaration.Schema)
	if err != nil {
		return compiledSourceFrameMatch{}, err
	}
	var when runtimeExpression
	if declaration.When != nil {
		when, err = compileSourcePreludeExpression(*declaration.When, compiler, path+"/when", true)
	}
	return compiledSourceFrameMatch{schema: schema, when: when}, err
}

func compileSourcePreludeExpression(expression Expression, compiler *expressionCompiler, path string, isPredicate bool) (runtimeExpression, error) {
	plan, err := compiler.compilePlan(expression, path, expressionScope{}, 1)
	if err != nil {
		return runtimeExpression{}, err
	}
	if !localProjectionCondition(plan) || isPredicate && !isAssignable(plan.expression.result, BooleanType) {
		return runtimeExpression{}, fmt.Errorf("%s: requires a pure local expression with no execution authority", path)
	}
	return compiler.compileRuntimeExpression(plan)
}
