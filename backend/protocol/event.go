package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unsafe"

	"github.com/bytedance/sonic"
)

// --- event.go ---

type EventType string

const (
	SessionStarted      EventType = "session.started"
	SessionConfigured   EventType = "session.configured"
	ResponseStarted     EventType = "response.started"
	ItemStarted         EventType = "item.started"
	ItemDelta           EventType = "item.delta"
	ItemSnapshot        EventType = "item.snapshot"
	ItemFinished        EventType = "item.finished"
	UsageUpdated        EventType = "usage.updated"
	MetadataUpdated     EventType = "metadata.updated"
	ControlUpdated      EventType = "control.updated"
	ResponseFinished    EventType = "response.finished"
	OperationFailed     EventType = "operation.failed"
	OperationCancelled  EventType = "operation.cancelled"
	MediaReceived       EventType = "media.received"
	NativeEvent         EventType = "native"
	SessionConfigure    EventType = "session.configure"
	InputAppend         EventType = "input.append"
	InputCommit         EventType = "input.commit"
	ResponseCreate      EventType = "response.create"
	ResponseCancel      EventType = "response.cancel"
	ToolResultSubmitted EventType = "tool.result"
	SessionClose        EventType = "session.close"
)

// Media describes an already encoded payload. Reference identifies storage or
// transport-owned bytes; the protocol engine performs no automatic transcoding.
type Media struct {
	Type      string   `json:"type"`
	Format    string   `json:"format"`
	Sequence  Value    `json:"sequence,omitzero"`
	Timestamp Value    `json:"timestamp,omitzero"`
	Reference Resource `json:"reference"`
}

// ControlState preserves an opaque, source-bound session or continuation state.
// FrameNumber is assigned by source wire validation, never inferred from a
// provider's optional sequence field.
type ControlState struct {
	Kind        string     `json:"kind"`
	Payload     Value      `json:"payload"`
	Source      Provenance `json:"source"`
	FrameNumber int64      `json:"frameNumber,omitempty"`
}

// Event associates deltas and snapshots with stable session/response/item IDs.
type Event struct {
	prelude          *ConversionIssue
	rangeOrigin      *Event
	nativeDecoded    bool
	continuation     *continuationEntity
	auxiliary        *sourceFrameReceipt
	omittedAuxiliary *omittedEventReceipt
	controlReceipt   *controlEventReceipt
	omittedControl   *omittedEventReceipt
	Control          *ControlState      `json:"control,omitempty"`
	Metadata         []ResponseMetadata `json:"metadata,omitempty"`
	SchemaVersion    int                `json:"schemaVersion"`
	Source           Identity           `json:"source"`
	Type             EventType          `json:"type"`
	SessionID        Value              `json:"sessionId,omitzero"`
	ResponseID       Value              `json:"responseId,omitzero"`
	ItemID           Value              `json:"itemId,omitzero"`
	// ParentID references an open message or structured reasoning item. Index
	// remains response-wide; children are ordered by ItemStarted per collection.
	ParentID Value `json:"parentId,omitzero"`
	// Collection selects summary or reasoning_content on a reasoning parent.
	// Message children leave it empty.
	Collection string    `json:"collection,omitempty"`
	CallID     Value     `json:"callId,omitzero"`
	Sequence   Value     `json:"sequence,omitzero"`
	Index      *int      `json:"index,omitempty"`
	Delta      Value     `json:"delta,omitzero"`
	Item       *Node     `json:"item,omitempty"`
	Response   *Response `json:"response,omitempty"`
	Request    *Request  `json:"request,omitempty"`
	Usage      *Usage    `json:"usage,omitempty"`
	Media      *Media    `json:"media,omitempty"`
	Error      Value     `json:"error,omitzero"`
	Native     *Native   `json:"native,omitempty"`
	// Unmapped is semantic evidence of wire fields without a declared mapping.
	// It may survive same-wire frame replay, but cannot silently cross families.
	Unmapped *Native `json:"unmapped,omitempty"`
	// UnmappedPaths identifies source wire members that the source Mapping could
	// not interpret. These pointers grant no native replay or conversion authority.
	UnmappedPaths []string `json:"unmappedPaths,omitempty"`
}

// TaskStatus includes uncertain submission separately from provider failures.
type TaskStatus string

const (
	TaskSubmitting TaskStatus = "submitting"
	TaskUncertain  TaskStatus = "uncertain"
	TaskQueued     TaskStatus = "queued"
	TaskRunning    TaskStatus = "running"
	TaskCompleted  TaskStatus = "completed"
	TaskFailed     TaskStatus = "failed"
	TaskCancelled  TaskStatus = "cancelled"
)

// Task binds an upstream task and settlement identity to an immutable revision.
type Task struct {
	ID            string     `json:"id"`
	Protocol      Identity   `json:"protocol"`
	UpstreamID    Value      `json:"upstreamId,omitzero"`
	ModelSourceID string     `json:"modelSourceId"`
	SettlementID  string     `json:"settlementId"`
	Status        TaskStatus `json:"status"`
	CanCancel     bool       `json:"canCancel"`
	Result        *Response  `json:"result,omitempty"`
}

// --- event_containers.go ---

func collectedContainers(nodes []Node) []Node {
	out := cloneNodes(nodes)
	for i := range out {
		n := &out[i]
		*n = CanonicalReasoning(*n)
		n.Native, n.Source = nil, nil
		n.Metadata = comparableMetadata(n.Metadata)
		n.Children = collectedContainers(n.Children)
		if n.Kind != MessageNode && n.Kind != ServerToolNode {
			n.ID, n.Status = Value{}, Value{}
		}
		if n.ReasoningContent != nil {
			n.ReasoningContent = collectedContainers(n.ReasoningContent)
			if n.ReasoningContent == nil {
				n.ReasoningContent = []Node{}
			}
		}
	}
	return out
}

func hasMessageEvents(events []Event) bool {
	for _, event := range events {
		if event.Item != nil && event.Item.Kind == MessageNode {
			return true
		}
	}
	return false
}

// --- event_frame.go ---

type projectedEventSink struct {
	events   []EventInvocation
	frames   []EncodedEventFrame
	current  int
	previous int
}

func (sink *projectedEventSink) onEvent(index int) {
	sink.current = index
}

func (sink *projectedEventSink) onEmission(event Event, frameIndex int) {
	invocation := &sink.events[sink.current]
	for sink.previous < frameIndex {
		sink.frames = append(sink.frames, EncodedEventFrame{hasInvocation: true, interleaved: invocation.InterleavedThinking, values: invocation.Values, clientOutput: invocation.ClientOutput})
		sink.previous++
	}
	if event.Type == OperationFailed || event.Type == OperationCancelled {
		sink.frames[frameIndex].TerminalFailure = true
	}
}

type EventFrame struct {
	Events           []Event
	native           *Native
	nativeCleanDelta bool
	nativeOrigEvent  Event
	modelSpan        [2]int
	digest           [sha256.Size]byte
	encoderHash      string
	decoderHash      string
	wireDigest       [sha256.Size]byte
	hasWire          bool
	eventDigests     [][sha256.Size]byte
	onEmission       func(Event, int)
	sink             *projectedEventSink
	invocations      []EventInvocation
}

// HasNativeFrame reports whether decode retained a provenance-bound frame.
func (frame *EventFrame) HasNativeFrame() bool { return frame.native != nil }

// DecodeFrame uses request-owned DSL state and preserves an unchanged native
// frame independently of how many semantic events it contains.
func (compiled *Compiled) DecodeFrame(ctx context.Context, frame Value, options EvaluationContext) (*EventFrame, error) {
	return compiled.decodeFrame(ctx, DecodeEvent, frame, options)
}

func (compiled *Compiled) decodeFrame(ctx context.Context, direction Direction, frame Value, options EvaluationContext) (result *EventFrame, err error) {
	options, arena := options.borrowStreamInput()
	defer releaseStreamInput(arena)
	options, err = compiled.validateSourceFrame(ctx, direction, frame, options)
	if err != nil {
		return nil, compiled.runtimeError(direction, err)
	}
	if receipt := options.inputView.frameReceipt(); receipt != nil && receipt.class == wireFrameControl {
		return &EventFrame{}, nil
	}
	options, transaction, err := compiled.beginPackageTransaction(direction, options)
	if err != nil {
		return nil, compiled.runtimeError(direction, err)
	}
	defer func() { transaction.finish(err) }()
	options.compoundFrame = true
	isTransportControl := false
	options.transportControl = &isTransportControl
	events, err := compiled.decodeEvents(ctx, direction, frame, options)
	if err != nil {
		return nil, err
	}
	result = &EventFrame{Events: events, encoderHash: compiled.mappings[eventEncoder(direction)].definitionHash, decoderHash: compiled.mappings[direction].definitionHash}
	result.hashWire(frame)
	if compiled.native.Preserve && !isTransportControl && !options.skipNativeFrame {
		result.native = &Native{Source: Provenance{Protocol: compiled.identity, Direction: direction, Scope: options.Scope}, Value: frame}
		digest, err := digestSemanticEvents(events)
		if err != nil {
			return nil, err
		}
		result.digest = digest
	}
	return result, nil
}

// WithCrossProtocolStream omits per-frame native fingerprinting when the target
// protocol cannot replay source wire frames natively.
func (options EvaluationContext) WithCrossProtocolStream() EvaluationContext {
	options.skipNativeFrame = true
	return options
}

func (frame *EventFrame) hashWire(value Value) {
	if value.IsZero() {
		return
	}
	for _, event := range frame.Events {
		if event.Sequence.IsZero() {
			continue
		}
		raw := value.raw
		frame.wireDigest = sha256.Sum256(unsafe.Slice(unsafe.StringData(raw), len(raw)))
		frame.hasWire = true
		if len(frame.Events) == 1 {
			return
		}
		// Bind compound members to their ordinal so a reused sequence cannot hide
		// another event from the same wire frame.
		frame.eventDigests = make([][sha256.Size]byte, len(frame.Events))
		for index := range frame.Events {
			frame.eventDigests[index] = compoundFrameDigest(frame.wireDigest, index)
		}
		return
	}
}

func compoundFrameDigest(digest [sha256.Size]byte, index int) [sha256.Size]byte {
	var member [sha256.Size + 8]byte
	copy(member[:], digest[:])
	binary.LittleEndian.PutUint64(member[sha256.Size:], uint64(index))
	return sha256.Sum256(member[:])
}

// ConsumeEvent validates a projected event using its original wire-frame identity.
// Buffered or synthetic events without a frame retain semantic deduplication.
func (frame *EventFrame) ConsumeEvent(replay *EventReplay, index int, event Event) (bool, error) {
	if frame == nil || !frame.hasWire {
		return replay.Consume(event)
	}
	if index < 0 || index >= max(1, len(frame.eventDigests)) {
		return false, streamIssue(InvalidInput, "/frame", "event index is outside its wire frame")
	}
	digest := &frame.wireDigest
	if frame.eventDigests != nil {
		digest = &frame.eventDigests[index]
	}
	return replay.consume(event, digest)
}

// EncodeFrames expands the explicitly declared frame batch. An empty batch is
// a codec control event, never a fabricated terminal or an ignored failure.
func (compiled *Compiled) EncodeFrames(ctx context.Context, event Event, options EvaluationContext) ([]Value, error) {
	return compiled.encodeFrames(ctx, EncodeEvent, event, options)
}

func (compiled *Compiled) encodeFrames(ctx context.Context, direction Direction, event Event, options EvaluationContext) (frames []Value, err error) {
	return compiled.encodeFramesAfterCheck(ctx, direction, event, options, false)
}

func (compiled *Compiled) encodeFramesAfterCheck(ctx context.Context, direction Direction, event Event, options EvaluationContext, alreadyChecked bool) (frames []Value, err error) {
	noteMaterialization(ctx, direction)
	if event.omittedAuxiliary != nil || event.omittedControl != nil {
		if err := ctx.Err(); err != nil {
			return nil, compiled.runtimeError(direction, err)
		}
		return nil, compiled.runtimeError(direction, IssuesError(CheckEvent(event, compiled.target(direction, options), compiled.limits)))
	}
	if compiled.mappings[direction].frameBatch {
		if direction == EncodeEvent && options.packageTransaction == nil && compiled.nativeCodec != nil && compiled.nativeCodec.EncodeStreamEvent != nil {
			if nativeFrames, handled, err := compiled.nativeCodec.EncodeStreamEvent(ctx, compiled, &event, options); handled {
				return nativeFrames, compiled.runtimeError(direction, err)
			}
		}
		options, transaction, err := compiled.beginPackageTransaction(direction, options)
		if err != nil {
			return nil, compiled.runtimeError(direction, err)
		}
		defer func() { transaction.finish(err) }()
		if !alreadyChecked {
			if err := IssuesError(CheckEvent(event, compiled.target(direction, options), compiled.limits)); err != nil {
				return nil, compiled.runtimeError(direction, err)
			}
		}
		frames, err = encodePlannedEventFrames(ctx, compiled, direction, &event, options)
		return frames, compiled.runtimeError(direction, err)
	}
	value, err := compiled.encodeEventAfterCheck(ctx, direction, event, options, alreadyChecked)
	if err != nil {
		return nil, err
	}
	return []Value{value}, nil
}

// EncodeFrame applies the target codec once per semantic event. Same-wire
// unmodified frames replay exactly once after target capability validation.
func (compiled *Compiled) EncodeFrame(ctx context.Context, frame *EventFrame, options EvaluationContext) ([]Value, error) {
	return compiled.encodeFrame(ctx, EncodeEvent, frame, options)
}

func (compiled *Compiled) encodeFrame(ctx context.Context, direction Direction, frame *EventFrame, options EvaluationContext) ([]Value, error) {
	noteMaterialization(ctx, direction)
	return compiled.encodeCheckedFrame(ctx, direction, frame, options, false)
}

// EncodeConvertedFrame reconciles a completed conversion batch against the
// decode-time native digest and immediately encodes it. The equality proof never
// escapes this call, so publicly mutable EventFrame values still get checked on
// every EncodeFrame call. Callers must exclusively own events for the duration.
func (compiled *Compiled) EncodeConvertedFrame(ctx context.Context, frame *EventFrame, events []Event, options EvaluationContext) ([]Value, error) {
	return compiled.encodeConvertedFrame(ctx, frame, events, nil, options)
}

type EncodedEventFrame struct {
	Value           Value
	TerminalFailure bool
	hasInvocation   bool
	interleaved     bool
	values          Object
	clientOutput    *ClientOutput
}

// DeliveryOptions returns the invocation used for this physical frame.
func (frame EncodedEventFrame) DeliveryOptions(options EvaluationContext) EvaluationContext {
	if frame.hasInvocation {
		options.InterleavedThinking = frame.interleaved
		options.Values = frame.values
		options.ClientOutput = frame.clientOutput
	}
	return options
}

// EncodeProjectedEvents uses the original invocation metadata of buffered or
// synthesized events. An invocation can outlive the frame that supplied it.
func (compiled *Compiled) EncodeProjectedEvents(ctx context.Context, frame *EventFrame, events []EventInvocation, options EvaluationContext) ([]EncodedEventFrame, error) {
	ctx = options.withWireValidationContext(ctx)
	var singleEvent [1]Event
	var semantic []Event
	if len(events) == 1 {
		singleEvent[0] = events[0].Event
		semantic = singleEvent[:]
	} else {
		semantic = make([]Event, len(events))
		for index := range events {
			semantic[index] = events[index].Event
		}
	}
	sink := projectedEventSink{events: events, previous: -1}
	var original EventFrame
	if frame != nil {
		original = *frame
	}
	original.sink = &sink
	encoded, err := compiled.encodeConvertedFrame(ctx, &original, semantic, events, options)
	if err != nil {
		return nil, err
	}
	for index, value := range encoded {
		if index == len(sink.frames) {
			sink.frames = append(sink.frames, EncodedEventFrame{})
		}
		sink.frames[index].Value = value
	}
	return sink.frames, nil
}

func (compiled *Compiled) CheckProjectedEventPrefix(ctx context.Context, events []EventInvocation, options EvaluationContext) error {
	options.previewStreamState = true
	options.Diagnostics = nil
	options.State = options.State.previewNative()
	_, err := compiled.EncodeProjectedEvents(ctx, nil, events, options)
	return err
}

func (compiled *Compiled) encodeConvertedFrame(ctx context.Context, frame *EventFrame, events []Event, invocations []EventInvocation, options EvaluationContext) ([]Value, error) {
	noteMaterialization(ctx, EncodeEvent)
	if frame == nil {
		frame = &EventFrame{}
	}
	converted := *frame
	converted.Events = events
	converted.invocations = invocations
	needEventOrigin := len(compiled.mappings[EncodeEvent].semanticRanges) != 0
	needResponseOrigin := len(compiled.mappings[EncodeResponse].semanticRanges) != 0
	if needEventOrigin || needResponseOrigin {
		for index := range events {
			if events[index].SchemaVersion != ProtocolCoreVersion {
				continue
			}
			var original Event
			if len(frame.Events) == len(events) {
				original = frame.Events[index]
			}
			if needResponseOrigin && events[index].Response != nil && events[index].Response.rangeOrigin == nil {
				inheritResponseRangeOrigin(original.Response, events[index].Response)
			}
			if needEventOrigin && events[index].rangeOrigin == nil && !sameEventRangeInput(&original, &events[index]) {
				events[index].rangeOrigin = captureEventRangeOrigin(original)
			}
		}
	}
	if converted.native != nil && compiled.native.Preserve && CanPreserveNative(converted.native.Source, compiled.target(EncodeEvent, options)) {
		if converted.nativeCleanDelta && len(events) == 1 && isUnmodifiedCleanDelta(converted.nativeOrigEvent, events[0]) {
			// Unchanged native clean delta — exact field equality against the immutable decode snapshot proves semantic identity without SHA-256.
		} else {
			converted.nativeCleanDelta = false
			digest, err := digestSemanticEvents(events)
			if err != nil {
				return nil, err
			}
			if converted.digest != digest {
				converted.native = nil
			}
		}
	}
	return compiled.encodeCheckedFrame(ctx, EncodeEvent, &converted, options, true)
}

func cloneCleanDeltaEvent(ev Event) Event {
	cloned := ev
	if ev.Index != nil {
		idx := *ev.Index
		cloned.Index = &idx
	}
	return cloned
}

func isUnmodifiedCleanDelta(orig, current Event) bool {
	if current.SchemaVersion != orig.SchemaVersion ||
		current.Type != orig.Type ||
		current.ResponseID != orig.ResponseID ||
		current.ParentID != orig.ParentID ||
		current.ItemID != orig.ItemID ||
		current.CallID != orig.CallID ||
		current.Collection != orig.Collection ||
		current.SessionID != orig.SessionID ||
		current.Sequence != orig.Sequence ||
		current.Delta != orig.Delta ||
		current.Error != orig.Error {
		return false
	}
	if (orig.Index == nil) != (current.Index == nil) ||
		(orig.Index != nil && *orig.Index != *current.Index) {
		return false
	}
	return current.Item == nil && current.Response == nil && current.Request == nil &&
		current.Usage == nil && current.Media == nil && current.Control == nil &&
		current.Native == nil && current.Unmapped == nil && len(current.Metadata) == 0 &&
		current.rangeOrigin == nil && current.auxiliary == nil && current.omittedAuxiliary == nil &&
		current.controlReceipt == nil && current.omittedControl == nil && current.prelude == nil
}

func evaluateNativeWhen(ctx context.Context, compiled *Compiled, direction Direction, frame *EventFrame, options EvaluationContext) (bool, error) {
	predicate := compiled.mappings[direction].nativeWhen
	if !predicate.isBound() {
		return true, nil
	}
	view := newInputView(frame.native.Value)
	state := evaluation{
		ctx:               ctx,
		input:             view.value,
		root:              view.value,
		valueReader:       &view.borrowed,
		objectReader:      view.objectReader(),
		inputView:         view,
		streamTransaction: options.packageTransaction,
		runtime:           bindEvaluationRuntime(compiled, direction, options),
		budget:            &evaluationBudget{limits: compiled.limits, stepLimit: compiled.limits.Nodes},
	}
	value, err := predicate.evaluate(state)
	if err != nil {
		return false, compiled.mappingError(direction, err)
	}
	allow, err := readBoolean(value)
	if err != nil {
		return false, compiled.mappingError(direction, err)
	}
	return allow, nil
}

func (compiled *Compiled) encodeCheckedFrame(ctx context.Context, direction Direction, frame *EventFrame, options EvaluationContext, checked bool) (result []Value, err error) {
	if direction == EncodeEvent && len(frame.Events) == 1 && (checked || frame.Events[0].nativeDecoded) &&
		compiled.mappings[direction].frameBatch && compiled.nativeCodec != nil && compiled.nativeCodec.EncodeStreamEvent != nil {
		canNativeStream := frame.native == nil
		replayNative := false
		if !canNativeStream && checked && frame.nativeCleanDelta && compiled.native.Preserve &&
			CanPreserveNative(frame.native.Source, compiled.target(direction, options)) &&
			frame.encoderHash == compiled.mappings[direction].definitionHash &&
			frame.decoderHash == compiled.mappings[eventDecoder(direction)].definitionHash &&
			CheckScope(frame.native.Source.Scope, compiled.target(direction, options).Scope) {
			canNativeStream = true
			replayNative = true
		}
		if canNativeStream {
			eventOptions := options
			if len(frame.invocations) != 0 {
				eventOptions = frame.invocations[0].deliveryOptions(options)
			}
			if replayNative {
				allowReplay, predErr := evaluateNativeWhen(ctx, compiled, direction, frame, eventOptions)
				if predErr != nil {
					return nil, compiled.runtimeError(direction, predErr)
				}
				if !allowReplay {
					canNativeStream = false
				} else {
					replayedRaw, canSplice := spliceReplayedFrameModel(frame.native.Value.raw, frame.modelSpan, options.clientModel, compiled.wireLimits(ctx, direction).BufferBytes)
					if !canSplice {
						canNativeStream = false
					} else {
						eventOptions.observedNativeFrame = Value{raw: replayedRaw}
					}
				}
			}
			if canNativeStream {
				if nativeFrames, handled, nErr := compiled.nativeCodec.EncodeStreamEvent(ctx, compiled, &frame.Events[0], eventOptions); handled {
					if nErr != nil {
						return nil, compiled.runtimeError(direction, nErr)
					}
					if len(nativeFrames) != 0 {
						if frame.sink != nil {
							frame.sink.onEvent(0)
							frame.sink.onEmission(frame.Events[0], len(nativeFrames)-1)
						} else if frame.onEmission != nil {
							frame.onEmission(frame.Events[0], len(nativeFrames)-1)
						}
					}
					return nativeFrames, nil
				}
			}
		}
	}
	options, transaction, err := compiled.beginPackageTransaction(direction, options)
	if err != nil {
		return nil, compiled.runtimeError(direction, err)
	}
	if !options.previewStreamState {
		defer func() { transaction.finish(err) }()
	}
	target := compiled.target(direction, options)
	canReplay := compiled.native.Preserve && frame.native != nil && CanPreserveNative(frame.native.Source, target)
	if canReplay {
		if frame.encoderHash == "" || frame.encoderHash != compiled.mappings[direction].definitionHash || frame.decoderHash != compiled.mappings[eventDecoder(direction)].definitionHash {
			return nil, streamIssue(UnsupportedNative, "/frame", "native frame replay requires equivalent event encoders and decoders; an explicit mapping cannot be bypassed")
		}
		if !CheckScope(frame.native.Source.Scope, target.Scope) {
			return nil, streamIssue(ResourceScopeMismatch, "/frame", "native frame scope differs from target")
		}
		if !checked {
			same := false
			if frame.nativeCleanDelta && len(frame.Events) == 1 && isUnmodifiedCleanDelta(frame.nativeOrigEvent, frame.Events[0]) {
				same = true
			} else {
				digest, err := digestSemanticEvents(frame.Events)
				if err != nil {
					return nil, err
				}
				same = frame.digest == digest
			}
			if !same {
				mapping := compiled.mappings[direction]
				if len(frame.Events) == 1 && !mapping.frameBatch {
					event := frame.Events[0]
					event.Native = frame.native
					return frame.encodeSingleEvent(ctx, compiled, direction, event, options)
				}
				return nil, fmt.Errorf("modified compound native frame requires explicit wire mutations")
			}
		}
		var predErr error
		canReplay, predErr = evaluateNativeWhen(ctx, compiled, direction, frame, options)
		if predErr != nil {
			return nil, predErr
		}
	}
	if canReplay && compiled.mappings[direction].readsOutputStream && !compiled.mappings[direction].preservesDynamicNative {
		if len(frame.Events) != 1 {
			return nil, streamIssue(UnsupportedNative, "/frame", "compound native frames require explicit dynamic field ownership before reading output stream metadata")
		}
		// The single-event encoder must run to decide
		// whether this event actually reads mutable output-stream metadata.
		event := frame.Events[0]
		event.Native = frame.native
		return frame.encodeSingleEvent(ctx, compiled, direction, event, options)
	}
	var replayedFrame Value
	if canReplay {
		replayedRaw, canSplice := spliceReplayedFrameModel(frame.native.Value.raw, frame.modelSpan, options.clientModel, compiled.wireLimits(ctx, direction).BufferBytes)
		if canSplice {
			replayedFrame = Value{raw: replayedRaw}
			options.observedNativeFrame = replayedFrame
		} else {
			canReplay = false
		}
	}
	var frames []Value
	for index, event := range frame.Events {
		if frame.sink != nil {
			frame.sink.onEvent(index)
		}
		if err := IssuesError(CheckEvent(event, target, compiled.limits)); err != nil {
			return nil, err
		}
		if isOmittedAuxiliaryEvent(event, target) || isOmittedControlEvent(event, target) {
			continue
		}
		// Pinned same-wire streams remain native throughout; source decoding and
		// replay validate the lifecycle before any original frame is emitted.
		if canReplay {

			if err := compiled.checkNativeEventEffects(ctx, direction, event, options); err != nil {
				return nil, err
			}
			if frame.sink != nil {
				frame.sink.onEmission(event, 0)
			} else if frame.onEmission != nil {
				frame.onEmission(event, 0)
			}

			continue
		}
		eventOptions := options
		if len(frame.invocations) != 0 {
			eventOptions = frame.invocations[index].deliveryOptions(options)
		}
		eventOptions.emissionOffset = len(frames)
		value, err := compiled.encodeFramesAfterCheck(ctx, direction, event, eventOptions, eventOptions.Scope == target.Scope)
		if err != nil {
			return nil, err
		}
		if len(frames) == 0 && len(frame.Events) == 1 {
			frames = value
		} else {
			frames = append(frames, value...)
		}
		if len(value) != 0 {
			if frame.sink != nil {
				frame.sink.onEmission(event, len(frames)-1)
			} else if frame.onEmission != nil {
				frame.onEmission(event, len(frames)-1)
			}
		}
	}
	if canReplay {
		return []Value{replayedFrame}, nil
	}
	return frames, nil
}

func (frame *EventFrame) encodeSingleEvent(ctx context.Context, compiled *Compiled, direction Direction, event Event, options EvaluationContext) ([]Value, error) {
	frames, err := compiled.encodeFrames(ctx, direction, event, options)
	if err == nil && len(frames) != 0 {
		if frame.sink != nil {
			frame.sink.onEmission(event, len(frames)-1)
		} else if frame.onEmission != nil {
			frame.onEmission(event, len(frames)-1)
		}
	}
	return frames, err
}

// Fingerprinting needs one temporary byte encoding, not an immutable Value
// followed by another mutable copy (and detachment above 64 KiB). []Event is
// not one of EncodeValue's special Value containers, so the codec and spelling
// are identical. The digest never escapes onto the wire or a public Event.
func digestSemanticEvents(events []Event) ([sha256.Size]byte, error) {
	encoded, err := sonic.ConfigStd.Marshal(events)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

// --- event_native_preview.go ---

func (state *EvaluationState) previewNative() *EvaluationState {
	if state == nil || state.retention.budget == nil {
		return state
	}
	private := *state
	budget := *state.retention.budget
	private.retention.budget = &budget
	return &private
}

func clonePreviewEntries[K comparable, V any](entries map[K]*V, isolate func(*V)) map[K]*V {
	if entries == nil {
		return nil
	}
	cloned := make(map[K]*V, len(entries))
	for key, entry := range entries {
		pending := *entry
		isolate(&pending)
		cloned[key] = &pending
	}
	return cloned
}

func (transaction *packageStreamTransaction) previewNative() *packageStreamTransaction {
	if transaction == nil {
		return nil
	}
	preview := *transaction
	preview.owner = transaction.owner.previewNative()
	preview.diagnostics = nil
	preview.pendingDiagnostics = DiagnosticSink{}
	preview.dispositions = slices.Clone(transaction.dispositions)
	preview.trackChannels = maps.Clone(transaction.trackChannels)
	preview.aliasUpdates = maps.Clone(transaction.aliasUpdates)
	preview.arrayUpdates = maps.Clone(transaction.arrayUpdates)
	preview.positionEnds = maps.Clone(transaction.positionEnds)
	preview.toolCallUpdates = maps.Clone(transaction.toolCallUpdates)
	preview.bufferUpdates = clonePreviewEntries(transaction.bufferUpdates, func(pending *pendingStreamBuffer) {
		pending.fragments = slices.Clone(pending.fragments)
		pending.arrayFragments = slices.Clone(pending.arrayFragments)
	})
	preview.toolUpdates = clonePreviewEntries(transaction.toolUpdates, func(pending *pendingStreamTool) {
		pending.deltas = slices.Clone(pending.deltas)
	})
	preview.textUpdates = clonePreviewEntries(transaction.textUpdates, func(pending *pendingStreamText) {
		pending.deltas = slices.Clone(pending.deltas)
	})
	preview.positionUpdates = clonePreviewEntries(transaction.positionUpdates, func(pending *pendingStreamPositions) {
		pending.appended = slices.Clone(pending.appended)
	})
	preview.indexUpdates = slices.Clone(transaction.indexUpdates)
	for index := range preview.indexUpdates {
		preview.indexUpdates[index].values = maps.Clone(preview.indexUpdates[index].values)
	}
	preview.indexSourceUpdates = slices.Clone(transaction.indexSourceUpdates)
	for index := range preview.indexSourceUpdates {
		preview.indexSourceUpdates[index] = maps.Clone(preview.indexSourceUpdates[index])
	}
	if ranges := transaction.semanticRanges; ranges != nil {
		cloned := *ranges
		cloned.pending = clonePreviewEntries(ranges.pending, func(pending *pendingDeliveryText) {
			pending.positions.next.spans = slices.Clone(pending.positions.next.spans)
			pending.source.deltas = slices.Clone(pending.source.deltas)
			pending.output.deltas = slices.Clone(pending.output.deltas)
		})
		preview.semanticRanges = &cloned
	}
	return &preview
}

// --- event_prelude.go ---

type ProtocolEventPrelude struct {
	When     Expression `json:"when"`
	Response Expression `json:"response"`
	Reason   string     `json:"reason"`
}

type eventPreludeOptions struct {
	CoreVersion int                   `json:"coreVersion"`
	Target      Identity              `json:"target"`
	EncoderHash string                `json:"encoderHash"`
	Limits      Limits                `json:"limits"`
	Prelude     ProtocolEventPrelude  `json:"prelude"`
	Expressions map[string]Expression `json:"expressions,omitempty"`
	when        runtimeExpression
	response    runtimeExpression
}

type eventPreludeHeader struct {
	ID         Value  `json:"id,omitzero"`
	Model      Value  `json:"model,omitzero"`
	Attributes Object `json:"attributes,omitempty"`
}

func (compiled *Compiled) compileEventPrelude(declaration ProtocolConversionDefault, compiler *expressionCompiler) (ConversionRule, error) {
	if declaration.Phase != ConversionEvent || declaration.Use != "" || declaration.Recovery != nil || declaration.StreamDisposition != nil || declaration.Steps != nil || declaration.Auxiliary != nil || declaration.Control != nil || declaration.Collection || declaration.FrameUsage || declaration.Match.NodeKind != "" || declaration.Match.Path != "" || declaration.Match.Present != nil {
		return ConversionRule{}, fmt.Errorf("prelude requires a standalone event rule with route conditions only")
	}
	options := eventPreludeOptions{CoreVersion: compiled.CoreVersion(), Target: compiled.identity,
		EncoderHash: compiled.mappings[EncodeEvent].definitionHash, Limits: compiler.limits, Prelude: *declaration.Prelude}
	previous := compiler.mappingReferences
	compiler.mappingReferences = map[string]Expression{}
	err := options.compile(compiler, "/prelude")
	options.Expressions = compiler.mappingReferences
	compiler.mappingReferences = previous
	if err != nil {
		return ConversionRule{}, err
	}
	value, err := EncodeValue(options)
	if err != nil {
		return ConversionRule{}, err
	}
	rule := ConversionRule{ID: declaration.ID, Order: declaration.Order, Enabled: declaration.Enabled, Phase: declaration.Phase, Match: declaration.Match, Action: "event_prelude", Value: value}
	fingerprint, err := conversionRuleFingerprint(rule)
	if err != nil {
		return ConversionRule{}, err
	}
	options.Prelude.When, options.Prelude.Response, options.Expressions = Expression{}, Expression{}, nil
	rule.preparedOption = &preparedConversionOption{phase: rule.Phase, limits: compiler.limits, declarationHash: fingerprint, option: conversionOption{raw: value, value: options}}
	return rule, nil
}

func (options *eventPreludeOptions) compile(compiler *expressionCompiler, path string) error {
	if options.CoreVersion != ProtocolCoreVersion || options.Target.DefinitionID == "" || options.EncoderHash == "" || strings.TrimSpace(options.Prelude.Reason) == "" || options.Prelude.When.Op == "" {
		return fmt.Errorf("%s: requires a pinned target event encoder, explicit condition and reason", path)
	}
	scope := expressionScope{coreInput: reflect.TypeFor[Event](), canReadOperation: true}
	var err error
	options.when, err = compileWireRuntimePredicate(&options.Prelude.When, path+"/when", scope, compiler, 1)
	if err != nil {
		return err
	}
	response, err := compiler.compilePlan(options.Prelude.Response, path+"/response", scope, 1)
	if err != nil {
		return err
	}
	if !isAssignable(response.expression.result, ObjectType) {
		return fmt.Errorf("%s/response: requires a response header object", path)
	}
	options.response, err = compiler.compileRuntimeExpression(response)
	return err
}

func compileEventPreludeOption(rule ConversionRule, limits Limits) (conversionOption, error) {
	if rule.Phase != ConversionEvent || rule.Expression != nil || rule.Path != "" || rule.Match.NodeKind != "" || rule.Match.Path != "" || rule.Match.Present != nil {
		return conversionOption{}, fmt.Errorf("event_prelude requires an event declaration with route conditions only")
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
	var options eventPreludeOptions
	if err := decodeContract(rule.Value.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	if err := options.Limits.Validate(); err != nil {
		return conversionOption{}, err
	}
	compiler := newExpressionCompiler(intersectControlLimits(limits, options.Limits), options.Expressions)
	if err := options.compile(compiler, "/rules/"+rule.ID+"/value/prelude"); err != nil {
		return conversionOption{}, err
	}
	for name := range options.Expressions {
		if !compiler.used[name] {
			return conversionOption{}, fmt.Errorf("prelude expression %q is unreachable", name)
		}
	}
	compiler.releaseGraph()
	options.Prelude.When, options.Prelude.Response, options.Expressions = Expression{}, Expression{}, nil
	return conversionOption{raw: rule.Value, value: options}, nil
}

func (conversion *CompiledConversion) prependResponse(ctx context.Context, events []Event, route ConversionContext) ([]Event, bool, error) {
	for index, event := range events {
		switch event.Type {
		case ResponseStarted, OperationFailed, OperationCancelled:
			return events, true, nil
		case ItemStarted, ItemDelta, ItemSnapshot, ItemFinished, ResponseFinished:
		default:
			continue
		}
		for _, rule := range conversion.preludes {
			if !rule.Match.matchesRoute(route) {
				continue
			}
			prelude, err := conversion.createResponsePrelude(ctx, event, route, rule)
			if err != nil {
				return nil, false, err
			}
			if prelude == nil {
				continue
			}
			result := make([]Event, 0, len(events)+1)
			result = append(result, events[:index]...)
			result = append(result, *prelude)
			result = append(result, events[index:]...)
			return result, true, nil
		}
	}
	return events, false, nil
}

func (conversion *CompiledConversion) createResponsePrelude(ctx context.Context, event Event, route ConversionContext, rule ConversionRule) (*Event, error) {
	options := conversion.options[rule.ID].value.(eventPreludeOptions)
	if options.Target != route.Target || event.SchemaVersion != options.CoreVersion {
		return nil, streamIssue(InvalidInput, "/prelude", "response prelude does not match the pinned target and core version")
	}
	read := func(pointer []string) (JSONOutput, error) { return readCoreEventOutput(&event, pointer, nil) }
	limits := intersectControlLimits(conversion.phaseLimits(ctx, ConversionEvent), semanticLimits(options.Limits))
	response, issue, err := conversion.evaluateResponsePrelude(ctx, route, rule, options, limits, read)
	if err != nil || response == nil {
		return nil, err
	}
	prelude := &Event{SchemaVersion: options.CoreVersion, Type: ResponseStarted, Source: route.Target, ResponseID: response.ID, Response: response, prelude: issue}
	if err := checkSemanticValue(*prelude, limits); err != nil {
		return nil, err
	}
	return prelude, nil
}

func (conversion *CompiledConversion) evaluateResponsePrelude(ctx context.Context, route ConversionContext, rule ConversionRule, options eventPreludeOptions, limits Limits, read func([]string) (JSONOutput, error)) (*Response, *ConversionIssue, error) {
	contextValue, err := EncodeValue(struct {
		Model     string    `json:"model"`
		Transport Transport `json:"transport"`
	}{route.Model, route.Transport})
	if err != nil {
		return nil, nil, err
	}
	state := evaluation{ctx: ctx, inputReader: read, rootReader: read, context: contextValue, valueReader: &valueReader{},
		objectReader: newPlanObjectReader(contextValue, objectReuseReads), runtime: evaluationRuntime{isBound: true, operation: route.operation},
		budget: &evaluationBudget{limits: limits, stepLimit: min(conversion.limits.Nodes, options.Limits.Nodes)}}
	state.observeDocument(ctx, EncodeEvent)
	condition, err := options.when.evaluate(state)
	if err != nil {
		return nil, nil, err
	}
	shouldGenerate, err := readBoolean(condition)
	if err != nil || !shouldGenerate {
		return nil, nil, err
	}
	output, err := options.response.build(state)
	if err != nil {
		return nil, nil, err
	}
	if err := checkPlannedOutputLimits(output, limits, "event_prelude"); err != nil {
		return nil, nil, err
	}
	value, err := output.materialize(ctx)
	if err != nil {
		return nil, nil, err
	}
	if value.IsNull() {
		return nil, nil, streamIssue(InvalidInput, "/prelude/response", "prelude requires a response header object")
	}
	var header eventPreludeHeader
	if err := decodeContract(value.Bytes(), &header); err != nil {
		return nil, nil, err
	}
	response := &Response{SchemaVersion: options.CoreVersion, Source: route.Target, ID: header.ID, Model: header.Model, Attributes: header.Attributes}
	issue := &ConversionIssue{Code: ConversionNormalized, Severity: SeverityInfo, Fidelity: "preserved", Protocol: route.Target, Direction: EncodeEvent,
		Stage: "conversion.event", Path: "/response", Reason: options.Prelude.Reason, RuleID: rule.ID, PolicyHash: conversion.Hash,
		PolicyRevision: conversion.RuleRevisions[rule.ID], Evidence: conversion.Origins[rule.ID]}
	return response, issue, nil
}

// --- event_replay.go ---

type replayItem struct {
	openChildren       int
	parent             string
	collection         string
	hasSummaryChildren bool
	hasContentChildren bool
	wireID             Value
	role               Value
	kind               NodeKind
	input              InputKind
	callID             string
	name               string
	isFinished         bool
	summaryParts       int
	visibleParts       int
	reasoningForm      ReasoningForm
}

// EventReplay is the shared semantic event validator for fixtures and runtime
// sessions. It retains bounded identities/digests, not already-forwarded text.
type EventReplay struct {
	retention     streamReservation
	state         *StreamState
	sequence      *SequenceTracker
	items         map[string]*replayItem
	identities    *ItemIdentities
	limits        Limits
	embeddedItems int
	identityBytes int
	usageBytes    int
	target        Target
	usage         *Usage
	isTerminal    bool
	isReleased    bool
	terminal      EventType
}

// NewEventReplay creates isolated state for one response event sequence.
func NewEventReplay(target Target, limits Limits) (*EventReplay, error) {
	state, err := NewStreamState(limits)
	if err != nil {
		return nil, err
	}
	return &EventReplay{state: state, sequence: NewSequenceTracker(limits), items: map[string]*replayItem{}, identities: NewItemIdentities(limits.StateItems), limits: limits, target: target}, nil
}

// Consume validates one semantic event. False means an identical, explicitly
// sequenced event was already observed; callers must not forward it twice.
func (replay *EventReplay) Consume(event Event) (bool, error) {
	return replay.consume(event, nil)
}

func (replay *EventReplay) consume(event Event, digest *[sha256.Size]byte) (accepted bool, err error) {
	if replay.isReleased {
		return false, streamIssue(InvalidAssociation, "/state", "released event replay cannot resume")
	}
	defer func() {
		if err == nil && accepted {
			err = replay.checkRetainedBytes()
			accepted = err == nil
		}
	}()
	if err := IssuesError(CheckEvent(event, replay.target, replay.limits)); err != nil {
		return false, err
	}
	if receipt := event.auxiliary; receipt != nil {
		if err := receipt.checkLimits(replay.limits); err != nil {
			return false, resourceIssue(err, event.Source, DecodeEvent, "replay.event")
		}
	}
	if accepted, err := acceptEventDigest(replay.sequence, event, digest); err != nil || !accepted {
		return accepted, err
	}
	if replay.isTerminal && event.Type != UsageUpdated {
		return false, streamIssue(UpstreamContractViolation, "/type", "event arrived after terminal; only usage tails are permitted")
	}
	if event.Usage != nil {
		if err := replay.mergeUsage(event.Usage); err != nil {
			return false, err
		}
	}
	if event.Response != nil && event.Response.Usage != nil {
		if err := replay.mergeUsage(event.Response.Usage); err != nil {
			return false, err
		}
	}
	switch event.Type {
	case ItemStarted, ItemDelta, ItemSnapshot, ItemFinished:
		return true, replay.consumeItem(event.itemInput())
	case ResponseFinished, OperationFailed, OperationCancelled:
		if err := replay.consumeTerminal(event.Type); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (replay *EventReplay) consumeTerminal(kind EventType) error {
	if kind == ResponseFinished {
		if err := replay.completeTools(); err != nil {
			return err
		}
		if err := replay.state.Finish(); err != nil {
			return err
		}
	} else {
		// Failed/cancelled operations may legitimately leave partial arguments.
		replay.releaseToolInputs()
	}
	replay.isTerminal, replay.terminal = true, kind
	return nil
}

func (replay *EventReplay) releaseToolInputs() {
	for _, tool := range replay.state.tools {
		tool.input.Reset()
	}
	replay.state.buffered = 0
}

type streamItemInput struct {
	Type                            EventType
	ItemID, CallID, ParentID, Delta Value
	Collection                      string
	Index                           *int
	Item                            *Node
	Metadata                        []ResponseMetadata
}

func (event Event) itemInput() streamItemInput {
	return streamItemInput{Type: event.Type, ItemID: event.ItemID, CallID: event.CallID, ParentID: event.ParentID, Collection: event.Collection, Index: event.Index, Delta: event.Delta, Item: event.Item, Metadata: event.Metadata}
}

func (event streamItemInput) key(identities *ItemIdentities) (string, error) {
	return identities.resolve(event.ItemID, event.CallID, event.Index)
}

func (replay *EventReplay) consumeItem(event streamItemInput) error {
	key, err := event.key(replay.identities)
	if err != nil {
		return err
	}
	parent, err := replay.identities.Parent(event.ParentID)
	if err != nil {
		return err
	}
	if parent != "" {
		if err := replay.checkParent(replay.items[parent], event); err != nil {
			return err
		}
		if event.Collection == "" && event.Item != nil && !isMessageStreamChild(*event.Item) {
			return streamIssue(UnsupportedCapability, "/item", "message stream children require text, refusal, unstructured reasoning or client tool leaves")
		}
	}
	item := replay.items[key]
	if event.Type == ItemStarted {
		if item != nil {
			return streamIssue(InvalidAssociation, "/itemId", "item started more than once")
		}
		if event.Item == nil {
			return streamIssue(InvalidInput, "/item", "item start requires semantic item kind")
		}
		if err := replay.reserveItems(1); err != nil {
			return err
		}
		item = &replayItem{kind: event.Item.Kind, reasoningForm: event.Item.ReasoningForm, parent: parent, collection: event.Collection}
		if event.Item.Input != nil {
			item.input = event.Item.Input.Kind
		}
		replay.items[key] = item
		if parent != "" {
			p := replay.items[parent]
			p.openChildren++
			p.hasSummaryChildren = p.hasSummaryChildren || event.Collection == "summary"
			p.hasContentChildren = p.hasContentChildren || event.Collection == "reasoning_content"
		}
	}
	if item == nil {
		return streamIssue(InvalidAssociation, "/itemId", "delta or completion has no preceding item start")
	}
	previousBytes := item.retainedBytes()
	defer func() { replay.identityBytes += item.retainedBytes() - previousBytes }()
	if item.parent != parent {
		return streamIssue(InvalidAssociation, "/parentId", "item parent changed")
	}
	if item.collection != event.Collection {
		return streamIssue(InvalidAssociation, "/collection", "item collection changed")
	}
	if event.Type == ItemFinished && item.openChildren != 0 {
		return streamIssue(InvalidAssociation, "/parentId", "parent finished before its content")
	}
	if item.kind == MessageNode {
		if event.Item != nil {
			for _, entry := range []struct {
				value   Value
				current *Value
				path    string
			}{{event.Item.ID, &item.wireID, "/item/id"}, {event.Item.Role, &item.role, "/item/role"}} {
				if entry.value.IsZero() {
					continue
				}
				if !entry.current.IsZero() && *entry.current != entry.value {
					return streamIssue(InvalidAssociation, entry.path, "message identity or role changed")
				}
				if entry.current.IsZero() {
					*entry.current = Value{raw: strings.Clone(entry.value.raw)}
				}
			}
		}
		if event.Item != nil && len(event.Item.Children) > 0 {
			return streamIssue(InvalidAssociation, "/item/children", "streamed message children require their own associated events")
		}
	}
	if item.isFinished {
		return streamIssue(UpstreamContractViolation, "/itemId", "content arrived after item completion")
	}
	if event.Item != nil && event.Item.Kind != item.kind {
		return streamIssue(InvalidAssociation, "/item/kind", "item kind changed")
	}
	if event.Item != nil && event.Item.ReasoningForm != item.reasoningForm {
		return streamIssue(InvalidAssociation, "/item/reasoningForm", "reasoning representation changed")
	}
	if err := replay.consumeItemContent(key, item, event); err != nil {
		return err
	}
	if event.Type == ItemFinished {
		item.isFinished = true
		if parent != "" {
			replay.items[parent].openChildren--
		}
	}
	return nil
}

func isMessageStreamChild(node Node) bool {
	if node.ReasoningForm != "" || len(node.Children) != 0 || node.ReasoningContent != nil {
		return false
	}
	switch node.Kind {
	case TextNode, RefusalNode, ReasoningNode, ToolCallNode:
		return true
	default:
		return false
	}
}

func (replay *EventReplay) consumeItemContent(key string, item *replayItem, event streamItemInput) error {
	if item.kind == ToolCallNode {
		return replay.consumeTool(key, item, event)
	}
	if item.kind == ServerToolNode {
		return replay.consumeServerTool(key, item, event)
	}
	if event.Item != nil && item.reasoningForm != "" {
		if err := replay.trackReasoningSnapshot(key, item, event.Item); err != nil {
			return err
		}
	}
	if item.reasoningForm != "" && !event.Delta.IsZero() {
		return streamIssue(InvalidAssociation, "/delta", "structured reasoning text requires associated child events")
	}
	value := event.Delta
	isSnapshot := event.Type == ItemSnapshot || event.Type == ItemFinished || event.Type == ItemStarted
	if isSnapshot && event.Item != nil {
		value = event.Item.Payload
	}
	return replay.trackItemText(key, item.kind, value, isSnapshot)
}

func (replay *EventReplay) trackItemText(key string, kind NodeKind, value Value, isSnapshot bool) error {
	if value.IsZero() {
		return nil
	}
	if kind != TextNode && kind != ReasoningNode && kind != RefusalNode {
		return streamIssue(UnsupportedCapability, "/item", "media/native item accumulation requires its declared transport mechanism")
	}
	text, err := readString(value)
	if err != nil {
		return err
	}
	_, err = replay.state.TrackText(key, text, isSnapshot)
	return err
}

func (replay *EventReplay) checkParent(parent *replayItem, event streamItemInput) error {
	if parent == nil || parent.isFinished || parent.parent != "" {
		return streamIssue(InvalidAssociation, "/parentId", "content requires an open top-level parent")
	}
	if event.Collection == "" {
		if parent.kind != MessageNode {
			return streamIssue(InvalidAssociation, "/collection", "reasoning children require a collection")
		}
		return nil
	}
	if parent.kind != ReasoningNode || (parent.reasoningForm != SummaryReasoning && parent.reasoningForm != StructuredReasoning) {
		return streamIssue(InvalidAssociation, "/parentId", "collection requires a structured reasoning parent")
	}
	if event.Collection == "reasoning_content" && parent.reasoningForm != StructuredReasoning {
		return streamIssue(InvalidAssociation, "/collection", "visible content requires structured reasoning")
	}
	if event.Type == ItemStarted && ((event.Collection == "summary" && parent.summaryParts != 0) || (event.Collection == "reasoning_content" && parent.visibleParts != 0)) {
		return streamIssue(InvalidAssociation, "/collection", "embedded snapshots and associated children cannot share a collection")
	}
	return nil
}

func (replay *EventReplay) trackReasoningSnapshot(key string, item *replayItem, node *Node) error {
	for _, part := range []struct {
		name        string
		path        string
		nodes       []Node
		count       *int
		hasChildren bool
	}{
		{"summary", "/item/children", node.Children, &item.summaryParts, item.hasSummaryChildren},
		{"reasoning-content", "/item/reasoningContent", node.ReasoningContent, &item.visibleParts, item.hasContentChildren},
	} {
		if part.hasChildren {
			if len(part.nodes) != 0 {
				return streamIssue(InvalidAssociation, part.path, "associated children cannot be replaced by an embedded snapshot")
			}
			continue
		}
		if part.nodes == nil {
			continue // Metadata updates do not replace a text collection.
		}
		if len(part.nodes) < *part.count {
			return streamIssue(UpstreamContractViolation, part.path, "reasoning snapshot removed an emitted part")
		}
		additional := len(part.nodes) - *part.count
		if err := replay.reserveItems(additional); err != nil {
			return err
		}
		for index, child := range part.nodes {
			text, err := readString(child.Payload)
			if err != nil {
				return err
			}
			trackerKey := fmt.Sprintf("%s/%s/%d", key, part.name, index)
			if _, err := replay.state.TrackText(trackerKey, text, true); err != nil {
				return err
			}
			if index >= *part.count {
				replay.identityBytes += len(trackerKey)
			}
		}
		replay.embeddedItems += additional
		*part.count = len(part.nodes)
	}
	return nil
}

func (replay *EventReplay) consumeTool(key string, item *replayItem, event streamItemInput) error {
	value := event.Delta
	isSnapshot := event.Type == ItemSnapshot || event.Type == ItemFinished || event.Type == ItemStarted
	if event.Item != nil {
		if !event.Item.Name.IsZero() {
			name, err := readString(event.Item.Name)
			if err != nil {
				return err
			}
			if item.name != "" && item.name != name {
				return streamIssue(InvalidAssociation, "/item/name", "tool name changed")
			}
			item.name = name
		}
		if !event.Item.CallID.IsZero() {
			callID, err := readString(event.Item.CallID)
			if err != nil {
				return err
			}
			if item.callID != "" && item.callID != callID {
				return streamIssue(InvalidAssociation, "/item/callId", "tool call ID changed")
			}
			item.callID = callID
		}
		if event.Item.Input != nil {
			if event.Item.Input.Kind != item.input {
				return streamIssue(InvalidAssociation, "/item/input/kind", "tool input kind changed")
			}
			if isSnapshot {
				value = event.Item.Input.Value
			}
		}
	}
	if !event.CallID.IsZero() {
		id, err := readString(event.CallID)
		if err != nil {
			return err
		}
		if item.callID != "" && item.callID != id {
			return streamIssue(InvalidAssociation, "/callId", "tool call identity changed")
		}
		item.callID = id
	}
	if err := replay.state.ObserveTool(key, item.callID, item.input); err != nil {
		return err
	}
	if !value.IsZero() {
		var text string
		if isSnapshot && item.input == JSONInput {
			text = string(value.Bytes())
		} else {
			var err error
			text, err = readString(value)
			if err != nil {
				return err
			}
		}
		if err := replay.state.AppendTool(key, text, isSnapshot, event.Type == ItemFinished); err != nil {
			return err
		}
	} else if event.Type == ItemFinished {
		if err := replay.state.AppendTool(key, "", false, true); err != nil {
			return err
		}
	}
	return nil
}

func (replay *EventReplay) itemKey(event Event) (string, error) {
	return replay.identities.Resolve(event)
}

func (item *replayItem) retainedBytes() int {
	return item.wireID.Len() + item.role.Len() + len(item.callID) + len(item.name)
}

func (replay *EventReplay) retainedItems() int {
	items := len(replay.items) + replay.embeddedItems
	if replay.usage != nil {
		items += len(replay.usage.Details)
	}
	return items
}

func (replay *EventReplay) mergeUsage(update *Usage) error {
	replay.usage = MergeUsage(replay.usage, update)
	if err := replay.reserveItems(0); err != nil {
		return err
	}
	size, err := measureSemanticValue(replay.usage, replay.limits)
	if err != nil {
		return err
	}
	replay.usageBytes = size.bytes
	return nil
}

func (replay *EventReplay) reserveItems(additional int) error {
	items := replay.retainedItems() + additional
	if items > replay.limits.StateItems {
		return streamIssue(LimitExceeded, "/item", "stream identities and embedded content exceed the item limit")
	}
	// The latest sequence is a fixed lane fact. Older deduplication records
	// use only spare capacity and may expire as semantic state grows.
	replay.sequence.Trim(max(1, replay.limits.StateItems-items+1))
	return nil
}

func (replay *EventReplay) retainedBytes() int {
	return replay.identities.bytes + replay.identityBytes + replay.state.buffered + replay.usageBytes
}

func (replay *EventReplay) checkRetainedBytes() error {
	bytes := replay.retainedBytes()
	if bytes > replay.limits.BufferBytes {
		return streamIssue(LimitExceeded, "/item", "stream identities and buffered input exceed the buffer limit")
	}
	if replay.retention.budget != nil {
		items := replay.retainedItems()
		if err := replay.retention.check(items, bytes); err != nil {
			return err
		}
		replay.retention.commit(items, bytes)
	}
	return nil
}

func (replay *EventReplay) completeTools() error {
	for key, item := range replay.items {
		if (item.kind == MessageNode || item.kind == ServerToolNode || item.reasoningForm != "") && !item.isFinished {
			return streamIssue(UpstreamContractViolation, "/itemId", "response finished before its container")
		}
		if item.kind == ToolCallNode && (item.callID == "" || item.name == "") {
			return streamIssue(InvalidAssociation, key, "completed tool requires its name and call ID")
		}
	}
	return nil
}

// Finish requires a declared terminal; network EOF is not successful completion.
func (replay *EventReplay) Finish() error {
	if replay.isReleased {
		return streamIssue(InvalidAssociation, "/state", "released event replay cannot finish")
	}
	if !replay.isTerminal {
		return streamIssue(UpstreamContractViolation, "/type", "event sequence ended without a terminal")
	}
	if budget := replay.retention.budget; budget != nil {
		return budget.Check()
	}
	return nil
}

// Usage returns a copy of the merged counters, including usage after terminal.
func (replay *EventReplay) Usage() *Usage { return MergeUsage(nil, replay.usage) }

// Release drops request-owned identities, history and input buffers. A released
// replay cannot accept more events or establish successful completion.
func (replay *EventReplay) Release() {
	replay.releaseRetention()
	*replay = EventReplay{isReleased: true}
}

// --- event_value_ownership.go ---

func (reader *valueReader) detachValues(values ...*Value) {
	for _, value := range values {
		value.raw = reader.fragment(value.raw)
	}
}

func (reader *valueReader) detachEventObject(object Object) {
	for key, value := range object {
		value.raw = reader.fragment(value.raw)
		object[key] = value
	}
}

func (reader *valueReader) detachEventNative(native *Native) {
	if native != nil {
		reader.detachValues(&native.Value)
		if native.RequestContext != nil {
			reader.detachEventObject(native.RequestContext.Values)
		}
	}
}

type usageValueSpans struct {
	values []Value
}

func (spans *usageValueSpans) own(value Value, reader *valueReader) Value {
	if owned, found := spans.find(value); found {
		return owned
	}
	value.raw = reader.fragment(value.raw)
	spans.remember(value)
	return value
}

func (spans *usageValueSpans) find(value Value) (Value, bool) {
	if spans == nil {
		return Value{}, false
	}
	for _, owned := range spans.values {
		if owned == value {
			return owned, true
		}
	}
	return Value{}, false
}

func (spans *usageValueSpans) remember(value Value) {
	if !value.IsZero() && len(spans.values) < 16 {
		spans.values = append(spans.values, value)
	}
}

func (reader *valueReader) detachEventMetadata(metadata []ResponseMetadata) {
	for index := range metadata {
		reader.detachValues(&metadata[index].Value, &metadata[index].References)
	}
}

func (reader *valueReader) detachEventResources(resources []Resource, cache []CacheIntent) {
	for index := range resources {
		reader.detachValues(&resources[index].ID)
	}
	for index := range cache {
		intent := &cache[index]
		reader.detachValues(&intent.Value, &intent.TTL)
		if intent.Resource != nil {
			reader.detachValues(&intent.Resource.ID)
		}
	}
}

func (reader *valueReader) detachEventNodes(nodes []Node) {
	for index := range nodes {
		reader.detachEventNode(&nodes[index])
	}
}

func (reader *valueReader) detachEventNode(node *Node) {
	if node == nil {
		return
	}
	reader.detachValues(&node.Role, &node.ID, &node.CallID, &node.Name, &node.Status, &node.Payload)
	if node.Input != nil {
		reader.detachValues(&node.Input.Value)
	}
	reader.detachEventObject(node.Attributes)
	reader.detachEventMetadata(node.Metadata)
	reader.detachEventNative(node.Native)
	reader.detachEventResources(node.Resources, node.Cache)
	reader.detachEventNodes(node.Children)
	reader.detachEventNodes(node.ReasoningContent)
}

// --- frame_usage.go ---

const frameUsageCounterBytes = 8

type frameUsageObservation struct {
	source, target Identity
	scope          Scope
	byResponse     map[string]*Usage
	unassigned     *Usage
	onlyResponse   string
}

func (f *frameUsageObservation) isEmpty() bool {
	return f == nil || (len(f.byResponse) == 0 && f.unassigned == nil)
}

// WithFrameUsage binds an immutable numeric snapshot of this source frame when
// an enabled event rule requests it. A bound frame without counters is distinct
// from missing frame context. Attribution, billing and unknown raw objects are
// excluded; source events and their accounting remain unchanged.
func (conversion *CompiledConversion) WithFrameUsage(route ConversionContext, events []Event) (ConversionContext, error) {
	return conversion.withFrameUsage(route, len(events), func(index int) frameUsageRegions {
		event := &events[index]
		return selectFrameUsageRegions(event.ResponseID, event.Usage, event.Response)
	})
}

type frameUsageRegions struct {
	id              Value
	event, response *Usage
}

func selectFrameUsageRegions(responseID Value, usage *Usage, response *Response) frameUsageRegions {
	selected := frameUsageRegions{id: responseID, event: usage}
	if response != nil {
		if selected.id.IsZero() || selected.id.IsNull() {
			selected.id = response.ID
		}
		selected.response = response.Usage
	}
	return selected
}

func (conversion *CompiledConversion) withFrameUsage(route ConversionContext, count int, selectEvent func(int) frameUsageRegions) (ConversionContext, error) {
	route.frameUsage = nil
	if conversion == nil || !conversion.needsFrameUsage {
		return route, nil
	}
	if count > conversion.limits.Nodes {
		return route, resourceFailure("frame_usage", "events", conversion.limits.Nodes, count)
	}
	facts := &frameUsageObservation{source: route.Source, target: route.Target, scope: route.Scope}
	budget := frameUsageBudget{limits: conversion.limits, nodes: count}
	var identity Value
	hasCounters, hasMultipleResponses := false, false
	for index := range count {
		event := selectEvent(index)
		if err := budget.observe(event); err != nil {
			return route, err
		}
		hasCounters = hasCounters || event.hasCounters()
		id := event.id
		if !id.IsZero() && !id.IsNull() {
			if identity.IsZero() {
				identity = id
			} else if !hasMultipleResponses {
				hasMultipleResponses = !equalValues(identity, id)
			}
		}
	}
	if !hasCounters {
		route.frameUsage = facts
		return route, nil
	}
	if !hasMultipleResponses && !identity.IsZero() {
		id, err := readString(identity)
		if err != nil {
			return route, err
		}
		facts.onlyResponse = strings.Clone(id)
	}
	// Decide whether unassigned counters have one unambiguous owner before
	// merging. Their position in the original frame still controls precedence.
	for index := range count {
		event := selectEvent(index)
		if !event.hasCounters() {
			continue
		}
		id, err := frameUsageIdentity(event.id)
		if err != nil {
			return route, err
		}
		if id == "" {
			id = facts.onlyResponse
		}
		var usage *Usage
		if id == "" {
			usage = facts.unassigned
		} else {
			usage = facts.byResponse[id]
			if usage == nil && len(facts.byResponse) >= conversion.limits.StateItems {
				return route, resourceFailure("frame_usage", "responses", conversion.limits.StateItems, len(facts.byResponse)+1)
			}
		}
		usage = mergeFrameUsage(usage, event.event)
		usage = mergeFrameUsage(usage, event.response)
		if id == "" {
			facts.unassigned = usage
			continue
		}
		if facts.byResponse == nil {
			facts.byResponse = make(map[string]*Usage)
		}
		facts.byResponse[strings.Clone(id)] = usage
	}
	for _, usage := range facts.byResponse {
		ownFrameUsage(usage)
	}
	if facts.unassigned != nil {
		ownFrameUsage(facts.unassigned)
	}
	route.frameUsage = facts
	return route, nil
}

func frameUsageIdentity(id Value) (string, error) {
	if id.IsZero() || id.IsNull() {
		return "", nil
	}
	return readString(id)
}

// Snapshot bounds count only the numeric observation being copied. Source
// shape and lifecycle validation remain at their existing stream boundary.
type frameUsageBudget struct {
	limits       Limits
	nodes, bytes int
}

func (budget *frameUsageBudget) observe(event frameUsageRegions) error {
	if err := budget.reserve(0, event.id.Len()); err != nil {
		return err
	}
	if err := budget.usage(event.event); err != nil {
		return err
	}
	return budget.usage(event.response)
}

func (budget *frameUsageBudget) usage(usage *Usage) error {
	if usage == nil {
		return nil
	}
	if err := budget.reserve(len(usage.Details), 0); err != nil {
		return err
	}
	for _, counter := range []*Counter{usage.Input, usage.Output, usage.Total, usage.CacheRead, usage.CacheCreation} {
		if counter != nil {
			if err := budget.reserve(1, frameUsageCounterBytes+len(counter.Origin)); err != nil {
				return err
			}
		}
	}
	for name, counter := range usage.Details {
		if err := budget.reserve(0, len(name)+frameUsageCounterBytes+len(counter.Origin)); err != nil {
			return err
		}
	}
	return nil
}

func (budget *frameUsageBudget) reserve(nodes, bytes int) error {
	if nodes > budget.limits.Nodes-budget.nodes {
		return resourceFailure("frame_usage", "nodes", budget.limits.Nodes, budget.nodes+nodes)
	}
	if bytes > budget.limits.BufferBytes-budget.bytes {
		return resourceFailure("frame_usage", "bytes", budget.limits.BufferBytes, budget.bytes+bytes)
	}
	budget.nodes += nodes
	budget.bytes += bytes
	return nil
}

func mergeFrameUsage(current, update *Usage) *Usage {
	if !hasFrameUsageCounters(update) {
		return current
	}
	numeric := Usage{Input: update.Input, Output: update.Output, Total: update.Total, CacheRead: update.CacheRead, CacheCreation: update.CacheCreation, Details: update.Details}
	return MergeUsage(current, &numeric)
}

func (event frameUsageRegions) hasCounters() bool {
	return hasFrameUsageCounters(event.event) || hasFrameUsageCounters(event.response)
}

func hasFrameUsageCounters(usage *Usage) bool {
	return usage != nil && (usage.Input != nil || usage.Output != nil || usage.Total != nil || usage.CacheRead != nil || usage.CacheCreation != nil || len(usage.Details) != 0)
}

func ownFrameUsage(usage *Usage) {
	for _, counter := range []*Counter{usage.Input, usage.Output, usage.Total, usage.CacheRead, usage.CacheCreation} {
		if counter != nil {
			counter.Origin = CounterOrigin(strings.Clone(string(counter.Origin)))
		}
	}
	if len(usage.Details) != 0 {
		details := make(map[string]Counter, len(usage.Details))
		for name, counter := range usage.Details {
			counter.Origin = CounterOrigin(strings.Clone(string(counter.Origin)))
			details[strings.Clone(name)] = counter
		}
		usage.Details = details
	}
}

func (facts *frameUsageObservation) forEvent(event Event) (*Usage, error) {
	return facts.forRegions(event.ResponseID, event.Response)
}

func (facts *frameUsageObservation) forRegions(responseID Value, response *Response) (*Usage, error) {
	if facts.byResponse == nil && facts.unassigned == nil {
		return nil, nil
	}
	id, err := frameUsageIdentity(selectFrameUsageRegions(responseID, nil, response).id)
	if err != nil {
		return nil, err
	}
	if id == "" {
		if facts.onlyResponse != "" {
			return facts.byResponse[facts.onlyResponse], nil
		}
		return facts.unassigned, nil
	}
	return facts.byResponse[id], nil
}

func validFrameUsagePointer(pointer []string) bool {
	if len(pointer) == 0 {
		return true
	}
	switch pointer[0] {
	case "details":
		if len(pointer) <= 2 {
			return true
		}
		pointer = pointer[2:]
	case "input", "output", "total", "cacheRead", "cacheCreation":
		pointer = pointer[1:]
	default:
		return false
	}
	return len(pointer) == 0 || len(pointer) == 1 && (pointer[0] == "count" || pointer[0] == "origin")
}
