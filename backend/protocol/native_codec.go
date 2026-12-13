package protocol

import (
	"context"
	"fmt"
	"maps"
	"math"
	"math/bits"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/elysia-api/backend/protocol/native"
	"github.com/elysia-api/backend/protocol/wire"
)

// --- native_codec.go ---

type NativeProtocolCodec struct {
	PackageHash string
	ProtocolID  string
	// ContinuationMarker names the wire key that may carry a continuation.
	ContinuationMarker string
	// SameProtocolPassthrough vouches that this codec's proof logic was written
	// against the package's wire contract and default conversion rules, so a clean
	// same-protocol document may skip them. Build-time generated codecs set it for
	// their exact package; runtime-specialized codecs set it only when the
	// package's semantic content digest matches the embedded preset that the kernel
	// was proven against.
	SameProtocolPassthrough bool
	DecodeRequest           func(ctx context.Context, compiled *Compiled, input Value, options EvaluationContext) (*Request, bool, error)
	EncodeRequest           func(ctx context.Context, compiled *Compiled, request *Request, options EvaluationContext) (Value, bool, error)
	DecodeResponse          func(ctx context.Context, compiled *Compiled, input Value, options EvaluationContext) (*Response, bool, error)
	EncodeResponse          func(ctx context.Context, compiled *Compiled, response *Response, options EvaluationContext) (Value, bool, error)
	DecodeStreamFrame       func(ctx context.Context, v *WireStreamValidation, frame Value, options EvaluationContext) (*EventFrame, bool, error)
	EncodeStreamEvent       func(ctx context.Context, compiled *Compiled, event *Event, options EvaluationContext) ([]Value, bool, error)
	ConsumeStreamReceipt    func(v *WireStreamValidation, receipt *NativeEventDeliveryReceipt) (bool, error)
}

// NativePassthrough reports whether a clean same-protocol document may skip this
// package's default conversion rules. Both build-time generated codecs and
// runtime-specialized codecs whose semantic content digest matches the proven
// preset kernel grant this voucher.
func (compiled *Compiled) NativePassthrough() bool {
	return compiled != nil && compiled.nativeCodec != nil && compiled.nativeCodec.SameProtocolPassthrough
}

var nativeCodecRegistry native.Registry[*NativeProtocolCodec]

// RegisterNativeCodec registers an AOT-generated codec pinned to PackageHash.
func RegisterNativeCodec(codec *NativeProtocolCodec) {
	if codec == nil || codec.PackageHash == "" {
		return
	}
	nativeCodecRegistry.Register(codec.PackageHash, codec)
}

func lookupNativeCodec(hash string) *NativeProtocolCodec {
	codec, _ := nativeCodecRegistry.Lookup(hash)
	return codec
}

// Type aliases exported for AOT-generated codecs under protocol/builtin and protocol/codegen.
type (
	NativeReceiptKind            = native.ReceiptKind
	NativeRequestCodecConfig     = native.RequestCodecConfig
	NativeResponseCodecConfig    = native.ResponseCodecConfig
	NativeAnthropicStreamConfig  = native.AnthropicStreamConfig
	NativeOpenAIChatStreamConfig = native.OpenAIChatStreamConfig
	NativePackageMetadata        = native.PackageMetadata
)

const (
	NativeReceiptNone                    = native.ReceiptNone
	NativeReceiptOpenAIChatTextDelta     = native.ReceiptOpenAIChatTextDelta
	NativeReceiptAnthropicTextDelta      = native.ReceiptAnthropicTextDelta
	NativeReceiptAnthropicThinkingDelta  = native.ReceiptAnthropicThinkingDelta
	NativeReceiptAnthropicToolInputDelta = native.ReceiptAnthropicToolInputDelta
)

// NativeEventDeliveryReceipt allows WireStreamValidation.ConsumeTransformed to
// advance wire lifecycle and delivery-range trackers without re-parsing JSON
// when the frame was freshly emitted by a pinned native codec and unmodified.
type NativeEventDeliveryReceipt struct {
	Span            immutableSpan
	ProtocolHash    string
	Kind            NativeReceiptKind
	ResponseID      string
	EntityNamespace int
	EntityKey       string
	Text            string
	DeliveryChannel int
	DeliveryKey     string
	DeliveryPath    string
}

type nativeRequestProof struct {
	sourceHash         string
	limits             Limits
	origNodes          int
	origRaw            immutableSpan
	origModel          Value
	origStream         Value
	modelSpan          [2]int
	streamSpan         [2]int
	hasStream          bool
	hasMaxTokens       bool
	noUnknown          bool
	cleanSameProtoConv bool
	origContent        []Node
	origTools          []Tool
	origParams         int
	origParamMap       Object
	origClient         *ClientOutput
	origReason         *ReasoningIntent
	origToolCh         Value
	origCacheLen       int
	origResLen         int
}

type nativeResponseProof struct {
	sourceHash         string
	limits             Limits
	origRaw            immutableSpan
	origModel          Value
	origID             Value
	origStatus         Value
	modelSpan          [2]int
	noUnknown          bool
	cleanSameProtoConv bool
	origContent        []Node
	origUsage          *Usage
	origError          Value
	origAttrs          Object
	origMetaLen        int
}

// InspectNativeMetadata returns the compiled slot, index, and stream entity
// tables needed by protocol/codegen to emit hash-pinned native Go codecs.
func (compiled *Compiled) InspectNativeMetadata() NativePackageMetadata {
	meta := NativePackageMetadata{
		PackageHash:          compiled.hash,
		ProtocolID:           compiled.identity.DefinitionID,
		Family:               compiled.identity.Family,
		CoreVersion:          compiled.CoreVersion(),
		DecodeEventSlots:     map[string]int{},
		DecodeEventIndexes:   map[string]int{},
		EncodeEventSlots:     map[string]int{},
		EncodeEventIndexes:   map[string]int{},
		DecodeStreamNS:       map[string]int{},
		DecodeStreamEntities: map[string]int{},
		EncodeStreamNS:       map[string]int{},
		EncodeStreamEntities: map[string]int{},
		EncodeDeliveryRanges: len(compiled.mappings[EncodeEvent].deliveryRanges),
		DecodeOpName:         "generate",
		EncodeOpName:         "generate",
	}
	fillState := func(dir Direction, slots, indexes map[string]int) {
		st := compiled.mappings[dir].streamState
		if st == nil {
			return
		}
		for i, slot := range st.slots {
			name := slot.path
			if idx := strings.LastIndexByte(name, '/'); idx >= 0 {
				name = name[idx+1:]
			}
			slots[name] = i
		}
		for i, idx := range st.indexes {
			name := idx.path
			if sep := strings.LastIndexByte(name, '/'); sep >= 0 {
				name = name[sep+1:]
			}
			indexes[name] = i
		}
	}
	fillState(DecodeEvent, meta.DecodeEventSlots, meta.DecodeEventIndexes)
	fillState(EncodeEvent, meta.EncodeEventSlots, meta.EncodeEventIndexes)

	fillStream := func(dir Direction, nsMap, entMap map[string]int) {
		c := compiled.selectFinalWireContract(dir).packageStream
		if c == nil {
			return
		}
		for name, slot := range c.namespaceSlots {
			nsMap[name] = slot
		}
		for name, slot := range c.entitySlots {
			entMap[name] = slot
		}
	}
	fillStream(DecodeEvent, meta.DecodeStreamNS, meta.DecodeStreamEntities)
	fillStream(EncodeEvent, meta.EncodeStreamNS, meta.EncodeStreamEntities)

	if opSchema := compiled.operationSchemas["generate"]; opSchema != nil {
		for _, req := range opSchema.required {
			if req == "max_tokens" {
				meta.RequiresMaxTokens = true
			}
		}
	}
	return meta
}

// FastContainsJSONKey reports whether raw contains `"<key>"` using SIMD
// IndexByte('"') jumps so multi-megabyte base64 strings are skipped in one pass.
func FastContainsJSONKey(raw, key string) bool { return wire.FastContainsJSONKey(raw, key) }

// HasPossibleContinuationCarrier reports whether wire might contain a declared
// continuation carrier for this protocol. Returns true conservatively whenever
// no pinned native codec marker is present or unicode escapes appear in wire.
func (compiled *Compiled) HasPossibleContinuationCarrier(wireVal Value) bool {
	return compiled.HasPossibleContinuationCarrierText(wireVal.raw)
}

func (compiled *Compiled) HasPossibleContinuationCarrierText(raw string) bool {
	if compiled.packagePlan.continuation == nil || !compiled.packagePlan.continuation.extract.isBound() {
		return false
	}
	if compiled.nativeCodec == nil || compiled.nativeCodec.ContinuationMarker == "" {
		return true
	}
	marker := compiled.nativeCodec.ContinuationMarker
	if marker == "signature" || marker == "encrypted_content" {
		if wire.FastContainsJSONKey(raw, marker) {
			return true
		}
	} else if strings.Contains(raw, marker) {
		return true
	}
	return strings.IndexByte(raw, '\\') >= 0 && strings.Contains(raw, `\u`)
}

// NativeCanFastPath reports whether ctx and options allow executing a pinned
// native codec without bypassing tracing, previews, or active continuation
// carrier processing.
func NativeCanFastPath(ctx context.Context, options EvaluationContext) bool {
	if options.previewStreamState || options.continuationInput != nil || options.disableNativeRegions {
		return false
	}
	if options.continuation != nil && options.continuation.HasPending() {
		return false
	}
	if ctx.Value(materializationTraceKey{}) != nil {
		return false
	}
	return true
}

// NativeUnwrapPlainString validates that raw is a JSON string with no escape
// sequences and valid UTF-8, returning its unquoted slice without allocation.
func NativeUnwrapPlainString(raw string) (string, bool) { return wire.UnwrapPlainString(raw) }

// NativeParseInt64 parses a non-negative or signed JSON integer literal without allocation.
func NativeParseInt64(raw string) (int64, bool) { return wire.ParseInt64(raw) }

// NativeAppendJSONString appends a JSON-encoded string matching encoding/json
// HTML-safe escaping, using SWAR fast-copy when plain ASCII without special chars.
func NativeAppendJSONString(buf []byte, s string) []byte {
	if out, ok := wire.AppendPlainJSONString(buf, s); ok {
		return out
	}
	return append(buf, StringValue(s).raw...)
}

// NativeScanStringStrict scans a JSON string starting at raw[offset]=='"',
// verifying valid UTF-8 and valid escape sequences (no control chars < 0x20).
func NativeScanStringStrict(raw string, offset int) (int, bool, bool) {
	return wire.ScanStringStrict(raw, offset)
}

func nativeScanValueStrict(raw string, offset, depth int, limits Limits, nodes *int) (int, bool) {
	return wire.ScanValueStrict(raw, offset, depth, limits.Depth, limits.Nodes, nodes)
}

func nativeScanObjectFields(raw string, start int, cb func(key string, valStart, valEnd int) bool) (int, bool) {
	return wire.ScanObjectFields(raw, start, cb)
}

func nativeUTF16Length(s string) int64 { return wire.UTF16Length(s) }

// NativeSpliceStringField replaces raw[span[0]:span[1]] with newQuoted in one
// single allocation-minimal copy.
func NativeSpliceStringField(origRaw string, span [2]int, newQuoted string) Value {
	return Value{raw: wire.SpliceStringField(origRaw, span, newQuoted)}
}

// spliceReplayedFrameModel applies a client-requested model alias onto a
// replayed same-protocol stream frame in O(1) when the model span is known or
// by scanning top-level ("model"/"modelVersion") and nested envelope
// ("response"/"message") model fields.
func spliceReplayedFrameModel(raw string, knownSpan [2]int, clientModel Value, maxBytes int) (string, bool) {
	if clientModel.IsZero() {
		return raw, true
	}
	if knownSpan[1] > knownSpan[0] {
		spliced := wire.SpliceStringField(raw, knownSpan, clientModel.raw)
		return spliced, len(spliced) <= maxBytes
	}
	var span [2]int
	scanNestedModel := func(objStart int) bool {
		_, ok := nativeScanObjectFields(raw, objStart, func(k string, vs, ve int) bool {
			if k == "model" && vs < ve && raw[vs] == '"' {
				span = [2]int{vs, ve}
			}
			return true
		})
		return ok
	}
	if _, ok := nativeScanObjectFields(raw, 0, func(k string, vs, ve int) bool {
		switch k {
		case "model", "modelVersion":
			if vs < ve && raw[vs] == '"' {
				span = [2]int{vs, ve}
			}
		case "response", "message":
			if vs < ve && raw[vs] == '{' {
				return scanNestedModel(vs)
			}
		}
		return true
	}); !ok {
		return "", false
	}
	if span[1] <= span[0] {
		return raw, true
	}
	spliced := wire.SpliceStringField(raw, span, clientModel.raw)
	return spliced, len(spliced) <= maxBytes
}

func stampNativeWireProof(ctx context.Context, compiled *Compiled, direction Direction, opName string, val Value, limits Limits, options EvaluationContext) {
	scope := options.wireValidation
	if scope == nil {
		scope = scopedWireValidation(ctx)
	}
	if scope == nil {
		return
	}
	span := spanIdentity(val.raw)
	proofLimits := limits
	if direction == EncodeRequest {
		reqLimits := compiled.RequestLimits(ctx)
		if len(val.raw) <= reqLimits.BufferBytes && limits.Depth <= reqLimits.Depth && limits.Nodes <= reqLimits.Nodes {
			proofLimits = reqLimits
		}
	}
	scope.mu.Lock()
	scope.rootSpan = span
	scope.rootLimits = proofLimits
	scope.rootUTF8 = true
	scope.rootChecked = true
	if direction == EncodeResponse {
		scope.noResponseRanges = true
	}
	if validator, ok := compiled.selectFinalWireContract(direction).contextValidator.(*specWireValidator); ok {
		scope.spec = wireValidationReceipt{compiled: compiled, span: span, direction: direction, limits: proofLimits, validator: validator}
	}
	if opName != "" {
		if _, exists := compiled.operations[opName]; exists {
			scope.operation = wireValidationReceipt{compiled: compiled, operation: opName, span: span, limits: compiled.RequestLimits(ctx)}
		}
	}
	scope.mu.Unlock()
}

// --- native.go ---

type Limits struct {
	Depth       int `json:"depth"`
	Nodes       int `json:"nodes"`
	Mutations   int `json:"mutations"`
	StateItems  int `json:"stateItems"`
	BufferBytes int `json:"bufferBytes"`
}

// DefaultLimits returns an independent configuration value.
func DefaultLimits() Limits {
	return Limits{Depth: 64, Nodes: 100000, Mutations: 1024, StateItems: 4096, BufferBytes: 8 << 20}
}

// PackageSourceMaxNodes bounds an authored package's own JSON. Its schema
// constraints and verification samples are definition content that never
// travels on the wire, so they do not share the per-document runtime budget.
const PackageSourceMaxNodes = 250000

// definitionLimits widens the node budget for parsing and compiling an authored
// definition. A caller that passes its own limits is testing those limits and
// keeps them.
func definitionLimits(limits Limits) Limits {
	if limits == DefaultLimits() {
		limits.Nodes = PackageSourceMaxNodes
	}
	return limits
}

// Validate rejects incomplete or nonpositive resource limits.
func (limits Limits) Validate() error {
	if limits.Depth <= 0 || limits.Nodes <= 0 || limits.Mutations <= 0 || limits.StateItems <= 0 || limits.BufferBytes <= 0 {
		return fmt.Errorf("all protocol resource limits must be positive")
	}
	maxInt := int(^uint(0) >> 1)
	if limits.BufferBytes > maxInt/semanticByteMultiplier || limits.Nodes > maxInt/semanticNodeMultiplier || limits.Depth > maxInt/semanticDepthMultiplier {
		return fmt.Errorf("protocol limits exceed safe budget arithmetic")
	}
	return nil
}

// MutationOp specifies an explicit update to a native snapshot.
type MutationOp string

const (
	SetValue     MutationOp = "set"
	DeleteValue  MutationOp = "delete"
	ReplaceValue MutationOp = "replace"
)

// Mutation uses an RFC 6901 pointer. Set creates a final object key; replace
// and delete require an existing target. Parents are never implicitly created.
type Mutation struct {
	Op    MutationOp `json:"op"`
	Path  string     `json:"path"`
	Value Value      `json:"value,omitzero"`
}

// Target contains the pinned wire and resource identity used for conversion.
type Target struct {
	Protocol         Identity
	Direction        Direction
	Scope            Scope
	Capabilities     CapabilitySet
	eventEncoderHash string
	eventDecoderHash string
}

// CanPreserveNative requires an explicit family and wire-version match. A
// user-selected protocol ID or a vendor's type string is never sufficient.
func CanPreserveNative(source Provenance, target Target) bool {
	if source.Protocol.Family == "" || source.Protocol.WireVersion == "" || source.Protocol.Family != target.Protocol.Family || source.Protocol.WireVersion != target.Protocol.WireVersion {
		return false
	}
	return (source.Direction == DecodeRequest && target.Direction == EncodeRequest) ||
		(source.Direction == DecodeResponse && target.Direction == EncodeResponse) ||
		(source.Direction == DecodeEvent && target.Direction == EncodeEvent) ||
		(source.Direction == DecodeClientEvent && target.Direction == EncodeUpstreamEvent)
}

// CheckScope requires every restriction present in the source to match.
func CheckScope(source, target Scope) bool {
	return (source.Provider == "" || source.Provider == target.Provider) &&
		(source.Account == "" || source.Account == target.Account) &&
		(source.Model == "" || source.Model == target.Model) &&
		(source.Session == "" || source.Session == target.Session)
}

// PreserveNative replays compatible native JSON with explicit semantic edits.
// Cross-wire encoders must construct mapped output instead of calling this API.
func PreserveNative(native Native, target Target, mutations []Mutation, limits Limits) (Value, []ConversionIssue) {
	value, err := ReplayNative(native, target, mutations, limits)
	if err == nil {
		return value, nil
	}
	return Value{}, err.(*ConversionError).Issues
}

// ReplayNative preserves resource error causes for runtime callers. Authoring
// callers can retain the diagnostic-list API through PreserveNative.
func ReplayNative(native Native, target Target, mutations []Mutation, limits Limits) (Value, error) {
	issue := ConversionIssue{Severity: SeverityError, Protocol: target.Protocol, Direction: target.Direction,
		Stage: "encode", Path: native.Source.Path, Suggestion: "Declare an equivalent semantic mapping or use a compatible target."}
	if !CanPreserveNative(native.Source, target) {
		issue.Code, issue.Reason = UnsupportedNative, "native source family, wire version or direction is incompatible"
		return Value{}, &ConversionError{Issues: []ConversionIssue{issue}}
	}
	if !CheckScope(native.Source.Scope, target.Scope) {
		issue.Code, issue.Reason = ResourceScopeMismatch, "native resource scope differs from the selected target"
		return Value{}, &ConversionError{Issues: []ConversionIssue{issue}}
	}
	value, err := ApplyMutations(native.Value, mutations, limits)
	if err != nil {
		annotated := resourceIssue(err, target.Protocol, target.Direction, "preserve")
		if annotated != err {
			return Value{}, annotated
		}
		issue.Code, issue.Reason = InvalidMutation, err.Error()
		return Value{}, &ConversionError{Cause: err, Issues: []ConversionIssue{issue}}
	}
	return value, nil
}

// ApplyMutations applies an ordered patch transaction without changing the
// source. Failure returns no partially modified value.
func ApplyMutations(original Value, mutations []Mutation, limits Limits) (Value, error) {
	if err := limits.Validate(); err != nil {
		return Value{}, err
	}
	if original.IsZero() {
		return Value{}, fmt.Errorf("cannot edit an absent native node")
	}
	if len(mutations) > limits.Mutations {
		return Value{}, resourceFailure("mutation", "operations", limits.Mutations, len(mutations))
	}
	if err := checkValueLimits(original, limits); err != nil {
		return Value{}, err
	}
	result := original
	for index, mutation := range mutations {
		path, err := parsePointer(mutation.Path)
		if err != nil {
			return Value{}, fmt.Errorf("mutation %d: %w", index, err)
		}
		if len(path) > limits.Depth {
			return Value{}, resourceFailure("mutation", "depth", limits.Depth, len(path))
		}
		if mutation.Op != SetValue && mutation.Op != DeleteValue && mutation.Op != ReplaceValue {
			return Value{}, fmt.Errorf("mutation %d has unknown operation %q", index, mutation.Op)
		}
		if (mutation.Op == DeleteValue) != mutation.Value.IsZero() {
			return Value{}, fmt.Errorf("mutation %d requires a value only for set/replace", index)
		}
		if !mutation.Value.IsZero() {
			if err := checkValueLimits(mutation.Value, limits); err != nil {
				return Value{}, fmt.Errorf("mutation %d: %w", index, err)
			}
		}
		result, err = mutateValue(result, path, mutation)
		if err != nil {
			return Value{}, fmt.Errorf("mutation %d %s: %w", index, mutation.Path, err)
		}
		if err := checkValueLimits(result, limits); err != nil {
			return Value{}, fmt.Errorf("mutation %d: %w", index, err)
		}
	}
	return result, nil
}

func checkValueLimits(value Value, limits Limits) error {
	if len(value.raw) > limits.BufferBytes {
		return resourceFailure("wire", "bytes", limits.BufferBytes, len(value.raw))
	}
	meter := valueTokenMeter{limits: limits, domain: "wire"}
	return meter.scan(value.raw)
}

type valueTokenMeter struct {
	limits   Limits
	domain   string
	depth    int
	nodes    int
	maxDepth int
	depthAt  *[]int
	trace    *MaterializationTrace
	region   EngineRegion
}

func (meter *valueTokenMeter) scan(raw string) error {
	return meter.scanObserved(raw, meter.trace, meter.region)
}

func (meter *valueTokenMeter) scanObserved(raw string, _ *MaterializationTrace, _ EngineRegion) error {
	// Value is already valid JSON. Count the same tokens as Decoder.Token
	// without allocating decoded keys/scalars or reparsing nested snapshots.
	for offset := 0; offset < len(raw); offset++ {
		token := raw[offset]
		depthChange := 0
		switch token {
		case ' ', '\t', '\r', '\n', ',', ':':
			continue
		case '{', '[':
			depthChange = 1
		case '}', ']':
			depthChange = -1
		case '"':
			offset = jsonStringEnd(raw, offset) - 1
		default:
			offset = jsonValueEnd(raw, offset) - 1
		}
		if err := meter.consume(depthChange); err != nil {
			return err
		}
	}
	return nil
}

func (meter *valueTokenMeter) consume(depthChange int) error {
	meter.depth += depthChange
	if meter.depthAt != nil && meter.depth > meter.maxDepth {
		*meter.depthAt = append(*meter.depthAt, meter.nodes+1)
	}
	meter.maxDepth = max(meter.maxDepth, meter.depth)
	if depthChange > 0 && meter.depth > meter.limits.Depth {
		return resourceFailure(meter.domain, "depth", meter.limits.Depth, meter.depth)
	}
	meter.nodes++
	if meter.nodes > meter.limits.Nodes {
		return resourceFailure(meter.domain, "nodes", meter.limits.Nodes, meter.nodes)
	}
	return nil
}

func parsePointer(pointer string) ([]string, error) {
	if pointer == "" {
		return nil, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, fmt.Errorf("expected JSON pointer")
	}
	parts := strings.Split(pointer[1:], "/")
	for index, part := range parts {
		var token strings.Builder
		for offset := 0; offset < len(part); offset++ {
			if part[offset] != '~' {
				token.WriteByte(part[offset])
				continue
			}
			offset++
			if offset >= len(part) || (part[offset] != '0' && part[offset] != '1') {
				return nil, fmt.Errorf("invalid JSON pointer escape")
			}
			if part[offset] == '0' {
				token.WriteByte('~')
			} else {
				token.WriteByte('/')
			}
		}
		parts[index] = token.String()
	}
	return parts, nil
}

func mutateValue(current Value, path []string, mutation Mutation) (Value, error) {
	// Temporary fragments remain borrowed until the root owns its encoded bytes.
	// Each mutation still materializes before its original output-budget check.
	output, err := planValueMutation(current, path, mutation, &valueReader{})
	if err != nil {
		return Value{}, err
	}
	return output.Encode(context.Background())
}

func planValueMutation(current Value, path []string, mutation Mutation, reader *valueReader) (JSONOutput, error) {
	if len(path) == 0 {
		if mutation.Op == DeleteValue {
			return JSONOutput{}, fmt.Errorf("cannot delete the document root")
		}
		return JSONLeaf(mutation.Value), nil
	}
	if current.IsObject() {
		return planObjectMutation(current, path, mutation, reader)
	}
	if current.IsArray() {
		return planArrayMutation(current, path, mutation, reader)
	}
	return JSONOutput{}, fmt.Errorf("path traverses a scalar")
}

func planObjectMutation(current Value, path []string, mutation Mutation, reader *valueReader) (JSONOutput, error) {
	object, err := current.readObjectWithin(reader)
	if err != nil {
		return JSONOutput{}, err
	}
	key := path[0]
	child, hasChild := object[key]
	if !hasChild && (len(path) > 1 || mutation.Op != SetValue) {
		return JSONOutput{}, fmt.Errorf("target does not exist")
	}
	isDelete := len(path) == 1 && mutation.Op == DeleteValue
	var replacement JSONOutput
	if isDelete {
		delete(object, key)
	} else {
		replacement, err = planValueMutation(child, path[1:], mutation, reader)
		if err != nil {
			return JSONOutput{}, err
		}
	}
	fields := make(map[string]JSONOutput, len(object))
	for key, value := range object {
		fields[key] = JSONLeaf(value)
	}
	if !isDelete {
		fields[key] = replacement
	}
	return JSONObject(fields), nil
}

func planArrayMutation(current Value, path []string, mutation Mutation, reader *valueReader) (JSONOutput, error) {
	array, err := current.readArrayWithin(reader)
	if err != nil {
		return JSONOutput{}, err
	}
	index, err := strconv.Atoi(path[0])
	if err != nil || index < 0 || index >= len(array) || strconv.Itoa(index) != path[0] {
		return JSONOutput{}, fmt.Errorf("array index is invalid or outside the array")
	}
	isDelete := len(path) == 1 && mutation.Op == DeleteValue
	var replacement JSONOutput
	if isDelete {
		array = append(array[:index], array[index+1:]...)
	} else {
		replacement, err = planValueMutation(array[index], path[1:], mutation, reader)
		if err != nil {
			return JSONOutput{}, err
		}
	}
	items := make([]JSONOutput, len(array))
	for index, value := range array {
		items[index] = JSONLeaf(value)
	}
	if !isDelete {
		items[index] = replacement
	}
	return JSONArray(items), nil
}

// --- native_codec_requests.go ---

// injectedStreamNodes counts the "stream" key and false literal appended by
// nativeSpliceModelAndAppendStreamFalse.
const injectedStreamNodes = 2

func checkNodeAndDepth(nodes *int, depth int, limits Limits) bool {
	*nodes++
	return *nodes <= limits.Nodes && depth <= limits.Depth
}

func consumeNativeNode(nodes *int, limits Limits) bool {
	*nodes++
	return *nodes <= limits.Nodes
}

func isNonEmptyPlainString(raw string) bool {
	s, ok := NativeUnwrapPlainString(raw)
	return ok && s != ""
}

func safeAddNonNegativeInt64(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

func hasUnsupportedAnthropicNodeMeta(n Node) bool {
	return !n.ID.IsZero() || !n.Status.IsZero() ||
		len(n.Cache) != 0 || len(n.Resources) != 0 || len(n.Attributes) != 0 ||
		len(n.Metadata) != 0 || len(n.ReasoningContent) != 0 || n.ReasoningForm != "" ||
		n.Input != nil || !n.CallID.IsZero() || !n.Name.IsZero()
}

func canReplayNativeDocument(native *Native, compiled *Compiled, direction Direction, options EvaluationContext) bool {
	if !compiled.native.Preserve || native == nil || native.Source.Path != "" {
		return false
	}
	target := compiled.target(direction, options)
	return CanPreserveNative(native.Source, target) && CheckScope(native.Source.Scope, target.Scope)
}

func nativeParamsMatch(current, expected Object) bool {
	for k, v := range expected {
		if cur, ok := current[k]; !ok || cur != v {
			return false
		}
	}
	return true
}

func canSpliceRequestBase(req *Request, compiled *Compiled, limits Limits, options EvaluationContext) (*nativeRequestProof, bool) {
	if req == nil || req.nativeProof == nil || !canReplayNativeDocument(req.Native, compiled, EncodeRequest, options) {
		return nil, false
	}
	proof := req.nativeProof
	if proof.sourceHash != compiled.hash || !proof.noUnknown || proof.modelSpan[1] <= proof.modelSpan[0] {
		return nil, false
	}
	if spanIdentity(req.Native.Value.raw) != proof.origRaw {
		return nil, false
	}
	if limits.BufferBytes < proof.limits.BufferBytes || limits.Nodes < proof.limits.Nodes || limits.Depth < proof.limits.Depth {
		return nil, false
	}
	if req.Model.IsZero() || !isNonEmptyPlainString(req.Model.raw) {
		return nil, false
	}
	if req.SchemaVersion != ProtocolCoreVersion || req.OutputLimitDefault ||
		len(req.Cache) != proof.origCacheLen || len(req.Resources) != proof.origResLen ||
		req.Reasoning != proof.origReason || req.ToolChoice != proof.origToolCh ||
		!nativeSameRequestClientOutput(req.ClientOutput, proof.origClient) {
		return nil, false
	}
	if len(req.Content) != len(proof.origContent) || (len(req.Content) > 0 && &req.Content[0] != &proof.origContent[0]) {
		return nil, false
	}
	if len(req.Tools) != len(proof.origTools) || (len(req.Tools) > 0 && &req.Tools[0] != &proof.origTools[0]) {
		return nil, false
	}
	return proof, true
}

func nativeCanSpliceRequest(req *Request, compiled *Compiled, limits Limits, options EvaluationContext, requireMaxTokens bool) ([2]int, Value, bool) {
	proof, ok := canSpliceRequestBase(req, compiled, limits, options)
	if !ok || (requireMaxTokens && !proof.hasMaxTokens) {
		return [2]int{}, Value{}, false
	}
	// Streaming usage collection requires injecting stream_options unless include_usage was already true.
	if proof.hasStream && proof.origStream.raw == "true" && req.ClientOutput != nil && req.ClientOutput.CollectUsage {
		if req.ClientOutput.IncludeUsage == nil || !*req.ClientOutput.IncludeUsage {
			return [2]int{}, Value{}, false
		}
	}
	if proof.hasStream {
		curStream, hasStream := req.Parameters["stream"]
		if !hasStream || curStream != proof.origStream || len(req.Parameters) != proof.origParams {
			return [2]int{}, Value{}, false
		}
	} else {
		if _, hasNow := req.Parameters["stream"]; hasNow || len(req.Parameters) != proof.origParams {
			return [2]int{}, Value{}, false
		}
	}
	if proof.origParams > 0 && !nativeParamsMatch(req.Parameters, proof.origParamMap) {
		return [2]int{}, Value{}, false
	}
	return proof.modelSpan, req.Model, true
}

// nativeCanSpliceRequestWithStreamFalse checks whether only Model changed and
// gateway injected default stream=false into a request that originally omitted stream.
func nativeCanSpliceRequestWithStreamFalse(req *Request, compiled *Compiled, limits Limits, options EvaluationContext) ([2]int, Value, bool) {
	proof, ok := canSpliceRequestBase(req, compiled, limits, options)
	if !ok || proof.hasStream || proof.origNodes+injectedStreamNodes > limits.Nodes {
		return [2]int{}, Value{}, false
	}
	curStream, hasStream := req.Parameters["stream"]
	if !hasStream || curStream.raw != "false" || len(req.Parameters) != proof.origParams+1 {
		return [2]int{}, Value{}, false
	}
	if proof.origParams > 0 && !nativeParamsMatch(req.Parameters, proof.origParamMap) {
		return [2]int{}, Value{}, false
	}
	return proof.modelSpan, req.Model, true
}

func nativeSpliceModelAndAppendStreamFalse(origRaw string, span [2]int, newQuoted string) (Value, bool) {
	end := len(origRaw)
	for end > 0 && (origRaw[end-1] == ' ' || origRaw[end-1] == '\t' || origRaw[end-1] == '\r' || origRaw[end-1] == '\n') {
		end--
	}
	if end < 2 || origRaw[end-1] != '}' || span[1] >= end {
		return Value{}, false
	}
	const suffix = `,"stream":false}`
	buf := make([]byte, 0, end-(span[1]-span[0])+len(newQuoted)+len(suffix)-1)
	buf = append(buf, origRaw[:span[0]]...)
	buf = append(buf, newQuoted...)
	buf = append(buf, origRaw[span[1]:end-1]...)
	buf = append(buf, suffix...)
	return Value{raw: unsafe.String(unsafe.SliceData(buf), len(buf))}, true
}

func cloneClientOutputSnapshot(src *ClientOutput) *ClientOutput {
	if src == nil {
		return nil
	}
	copyOut := *src
	if src.IncludeUsage != nil {
		includeUsage := *src.IncludeUsage
		copyOut.IncludeUsage = &includeUsage
	}
	if src.ResponsesStorage != nil {
		storageCopy := *src.ResponsesStorage
		copyOut.ResponsesStorage = &storageCopy
	}
	return &copyOut
}

func cloneCounterSnapshot(src *Counter) *Counter {
	if src == nil {
		return nil
	}
	copyCounter := *src
	return &copyCounter
}

func cloneUsageSnapshot(src *Usage) *Usage {
	if src == nil {
		return nil
	}
	copyUsage := *src
	copyUsage.Input = cloneCounterSnapshot(src.Input)
	copyUsage.Output = cloneCounterSnapshot(src.Output)
	copyUsage.Total = cloneCounterSnapshot(src.Total)
	copyUsage.CacheRead = cloneCounterSnapshot(src.CacheRead)
	copyUsage.CacheCreation = cloneCounterSnapshot(src.CacheCreation)
	if len(src.Details) > 0 {
		copyUsage.Details = maps.Clone(src.Details)
	}
	return &copyUsage
}

func nativeSameRequestClientOutput(a, b *ClientOutput) bool {
	if a == b {
		return true
	}
	var ac, bc ClientOutput
	if a != nil {
		ac = *a
	}
	if b != nil {
		bc = *b
	}
	if ac.RequireContinuationState != bc.RequireContinuationState || ac.RawStreamOptions != bc.RawStreamOptions {
		return false
	}
	if (ac.IncludeUsage == nil) != (bc.IncludeUsage == nil) {
		return false
	}
	if ac.IncludeUsage != nil && *ac.IncludeUsage != *bc.IncludeUsage {
		return false
	}
	if (ac.ResponsesStorage == nil) != (bc.ResponsesStorage == nil) {
		return false
	}
	if ac.ResponsesStorage != nil && bc.ResponsesStorage != nil {
		as, bs := ac.ResponsesStorage, bc.ResponsesStorage
		// Clearing EffectiveUnknown (true -> false) while Effective stays unchanged is
		// performed by same-protocol conversion and does not alter wire output.
		if as.SourceCodec != bs.SourceCodec || as.Raw != bs.Raw ||
			as.Requested != bs.Requested || as.RequestedUnknown != bs.RequestedUnknown ||
			as.Effective != bs.Effective || (as.EffectiveUnknown && !bs.EffectiveUnknown) {
			return false
		}
	}
	return true
}

func nativeSameUsage(a, b *Usage) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	sameCounter := func(x, y *Counter) bool {
		if x == y {
			return true
		}
		if x == nil || y == nil {
			return false
		}
		return *x == *y
	}
	if !sameCounter(a.Input, b.Input) || !sameCounter(a.Output, b.Output) || !sameCounter(a.Total, b.Total) ||
		!sameCounter(a.CacheRead, b.CacheRead) || !sameCounter(a.CacheCreation, b.CacheCreation) {
		return false
	}
	if len(a.Details) != len(b.Details) || a.ExecutionSpeed != b.ExecutionSpeed || a.Executions != b.Executions ||
		a.Attribution != b.Attribution || a.CacheBilling != b.CacheBilling {
		return false
	}
	for k, v := range a.Details {
		if bv, ok := b.Details[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func nativeCanSpliceResponse(resp *Response, compiled *Compiled, limits Limits, options EvaluationContext) ([2]int, Value, bool) {
	if resp == nil || resp.nativeProof == nil || !canReplayNativeDocument(resp.Native, compiled, EncodeResponse, options) {
		return [2]int{}, Value{}, false
	}
	proof := resp.nativeProof
	if proof.sourceHash != compiled.hash || !proof.noUnknown || proof.modelSpan[1] <= proof.modelSpan[0] {
		return [2]int{}, Value{}, false
	}
	if spanIdentity(resp.Native.Value.raw) != proof.origRaw {
		return [2]int{}, Value{}, false
	}
	if limits.BufferBytes < proof.limits.BufferBytes || limits.Nodes < proof.limits.Nodes || limits.Depth < proof.limits.Depth {
		return [2]int{}, Value{}, false
	}
	if resp.Model.IsZero() || !isNonEmptyPlainString(resp.Model.raw) {
		return [2]int{}, Value{}, false
	}
	if resp.SchemaVersion != ProtocolCoreVersion || resp.ID != proof.origID || resp.Status != proof.origStatus ||
		resp.Error != proof.origError || !nativeSameUsage(resp.Usage, proof.origUsage) || len(resp.Metadata) != proof.origMetaLen {
		return [2]int{}, Value{}, false
	}
	if len(resp.Content) != len(proof.origContent) || (len(resp.Content) > 0 && &resp.Content[0] != &proof.origContent[0]) {
		return [2]int{}, Value{}, false
	}
	if len(resp.Attributes) != len(proof.origAttrs) || !nativeParamsMatch(resp.Attributes, proof.origAttrs) {
		return [2]int{}, Value{}, false
	}
	return proof.modelSpan, resp.Model, true
}

// ============================================================================
// OpenAI Chat Completions — Native Request & Response Codecs
// ============================================================================

// NativeDecodeOpenAIChatRequest decodes standard OpenAI Chat Completions wire
// requests into Core2 *Request in a single SWAR pass. Returns handled=false on
// any exotic field, unknown structure, or validation error so the VM runs.
func NativeDecodeOpenAIChatRequest(ctx context.Context, compiled *Compiled, input Value, options EvaluationContext, cfg NativeRequestCodecConfig) (*Request, bool, error) {
	if !NativeCanFastPath(ctx, options) || options.InterleavedThinking {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	limits := compiled.wireLimits(ctx, DecodeRequest)
	raw := input.raw
	if len(raw) == 0 || len(raw) > limits.BufferBytes {
		return nil, false, nil
	}
	// Root object scan
	nodes := 0
	if !checkNodeAndDepth(&nodes, 1, limits) {
		return nil, false, nil
	}
	var (
		modelVal, streamVal, tempVal, topPVal, maxTokVal, maxCompTokVal, stopVal, seedVal, nVal, userVal, parallelVal, freqVal, presVal Value
		modelSpan, streamSpan                                                                                                           [2]int
		hasModel, hasMessages, hasStream, hasMaxTokens, hasMaxCompTokens                                                                bool
		messagesStart, messagesEnd                                                                                                      int
		toolsStart, toolsEnd                                                                                                            int
		hasTools                                                                                                                        bool
		includeUsage                                                                                                                    *bool
		rawStreamOpts                                                                                                                   Value
		seenMask                                                                                                                        uint32
	)
	const (
		bitModel uint32 = 1 << iota
		bitMessages
		bitStream
		bitTemp
		bitTopP
		bitMaxTokens
		bitMaxCompTokens
		bitStop
		bitSeed
		bitN
		bitUser
		bitParallel
		bitFreq
		bitPres
		bitTools
		bitStreamOpts
	)
	endPos, ok := nativeScanObjectFields(raw, 0, func(key string, vs, ve int) bool {
		if !consumeNativeNode(&nodes, limits) { // key
			return false
		}
		vraw := raw[vs:ve]
		switch key {
		case "model":
			if seenMask&bitModel != 0 || !isNonEmptyPlainString(vraw) || !consumeNativeNode(&nodes, limits) {
				return false
			}
			seenMask |= bitModel
			modelVal = Value{raw: vraw}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case "messages":
			if seenMask&bitMessages != 0 || raw[vs] != '[' {
				return false
			}
			seenMask |= bitMessages
			messagesStart, messagesEnd = vs, ve
			hasMessages = true
		case "stream":
			if seenMask&bitStream != 0 || (vraw != "true" && vraw != "false") || !consumeNativeNode(&nodes, limits) {
				return false
			}
			seenMask |= bitStream
			streamVal = Value{raw: vraw}
			streamSpan = [2]int{vs, ve}
			hasStream = true
		case "temperature":
			if seenMask&bitTemp != 0 {
				return false
			}
			seenMask |= bitTemp
			if end, ok := nativeScanValueStrict(raw, vs, 1, limits, &nodes); !ok || end != ve || raw[vs] == '"' || raw[vs] == '{' || raw[vs] == '[' || vraw == "true" || vraw == "false" || vraw == "null" {
				return false
			}
			tempVal = Value{raw: vraw}
		case "top_p":
			if seenMask&bitTopP != 0 {
				return false
			}
			seenMask |= bitTopP
			if end, ok := nativeScanValueStrict(raw, vs, 1, limits, &nodes); !ok || end != ve || raw[vs] == '"' || raw[vs] == '{' || raw[vs] == '[' || vraw == "true" || vraw == "false" || vraw == "null" {
				return false
			}
			topPVal = Value{raw: vraw}
		case "max_tokens":
			if seenMask&bitMaxTokens != 0 {
				return false
			}
			seenMask |= bitMaxTokens
			if _, ok := NativeParseInt64(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			maxTokVal = Value{raw: vraw}
			hasMaxTokens = true
		case "max_completion_tokens":
			if seenMask&bitMaxCompTokens != 0 {
				return false
			}
			seenMask |= bitMaxCompTokens
			if _, ok := NativeParseInt64(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			maxCompTokVal = Value{raw: vraw}
			hasMaxCompTokens = true
		case "stop":
			if seenMask&bitStop != 0 {
				return false
			}
			seenMask |= bitStop
			if _, ok := NativeUnwrapPlainString(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			stopVal = Value{raw: vraw}
		case "seed":
			if seenMask&bitSeed != 0 {
				return false
			}
			seenMask |= bitSeed
			if _, ok := NativeParseInt64(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			seedVal = Value{raw: vraw}
		case "n":
			if seenMask&bitN != 0 {
				return false
			}
			seenMask |= bitN
			if nInt, ok := NativeParseInt64(vraw); !ok || nInt != 1 || !consumeNativeNode(&nodes, limits) {
				return false
			}
			nVal = Value{raw: vraw}
		case "user":
			if seenMask&bitUser != 0 {
				return false
			}
			seenMask |= bitUser
			if _, ok := NativeUnwrapPlainString(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			userVal = Value{raw: vraw}
		case "parallel_tool_calls":
			if seenMask&bitParallel != 0 || (vraw != "true" && vraw != "false") || !consumeNativeNode(&nodes, limits) {
				return false
			}
			seenMask |= bitParallel
			parallelVal = Value{raw: vraw}
		case "frequency_penalty":
			if seenMask&bitFreq != 0 {
				return false
			}
			seenMask |= bitFreq
			if end, ok := nativeScanValueStrict(raw, vs, 1, limits, &nodes); !ok || end != ve || raw[vs] == '"' || raw[vs] == '{' || raw[vs] == '[' || vraw == "true" || vraw == "false" || vraw == "null" {
				return false
			}
			freqVal = Value{raw: vraw}
		case "presence_penalty":
			if seenMask&bitPres != 0 {
				return false
			}
			seenMask |= bitPres
			if end, ok := nativeScanValueStrict(raw, vs, 1, limits, &nodes); !ok || end != ve || raw[vs] == '"' || raw[vs] == '{' || raw[vs] == '[' || vraw == "true" || vraw == "false" || vraw == "null" {
				return false
			}
			presVal = Value{raw: vraw}
		case "tools":
			if seenMask&bitTools != 0 || raw[vs] != '[' {
				return false
			}
			seenMask |= bitTools
			toolsStart, toolsEnd = vs, ve
			hasTools = true
		case "stream_options":
			if seenMask&bitStreamOpts != 0 || raw[vs] != '{' || !checkNodeAndDepth(&nodes, 2, limits) {
				return false
			}
			seenMask |= bitStreamOpts
			var gotInc bool
			var incVal bool
			endSO, okSO := nativeScanObjectFields(raw, vs, func(sk string, svs, sve int) bool {
				if !consumeNativeNode(&nodes, limits) || sk != "include_usage" || gotInc {
					return false
				}
				sv := raw[svs:sve]
				if (sv != "true" && sv != "false") || !consumeNativeNode(&nodes, limits) {
					return false
				}
				gotInc = true
				incVal = sv == "true"
				return true
			})
			if !okSO || endSO != ve || !consumeNativeNode(&nodes, limits) { // '}'
				return false
			}
			rawStreamOpts = Value{raw: vraw}
			if gotInc {
				b := incVal
				includeUsage = &b
			}
		default:
			return false
		}
		return true
	})
	if !ok || skipJSONSpace(raw, endPos) != len(raw) || !consumeNativeNode(&nodes, limits) || !hasModel || !hasMessages {
		return nil, false, nil
	}
	if hasMaxTokens && hasMaxCompTokens {
		return nil, false, nil
	}

	// Parse messages array in one pass
	content, ok := nativeDecodeOpenAIChatMessages(raw, messagesStart, messagesEnd, limits, &nodes, compiled.identity)
	if !ok {
		return nil, false, nil
	}

	var tools []Tool
	if hasTools {
		tools, ok = nativeDecodeOpenAIChatTools(raw, toolsStart, toolsEnd, limits, &nodes, compiled.identity)
		if !ok {
			return nil, false, nil
		}
	}

	// Build Parameters map
	params := make(Object, 4)
	if hasStream {
		params["stream"] = streamVal
	}
	if !tempVal.IsZero() {
		params["temperature"] = tempVal
	}
	if !topPVal.IsZero() {
		params["top_p"] = topPVal
	}
	if hasMaxCompTokens {
		params["max_output_tokens"] = maxCompTokVal
	} else if hasMaxTokens {
		params["max_output_tokens"] = maxTokVal
	}
	if !stopVal.IsZero() {
		params["stop"] = stopVal
	}
	if !seedVal.IsZero() {
		params["seed"] = seedVal
	}
	if !nVal.IsZero() {
		params["n"] = nVal
	}
	if !userVal.IsZero() {
		params["user"] = userVal
	}
	if !parallelVal.IsZero() {
		params["parallel_tool_calls"] = parallelVal
	}
	if !freqVal.IsZero() {
		params["frequency_penalty"] = freqVal
	}
	if !presVal.IsZero() {
		params["presence_penalty"] = presVal
	}
	if len(params) == 0 {
		params = nil
	}

	clientOut := &ClientOutput{
		IncludeUsage:     includeUsage,
		RawStreamOptions: rawStreamOpts,
		ResponsesStorage: &ResponsesStorageIntent{
			SourceCodec:      "openai-chat",
			Requested:        false,
			RequestedUnknown: false,
			Effective:        false,
			EffectiveUnknown: true,
		},
	}

	req := &Request{
		SchemaVersion: ProtocolCoreVersion,
		Source:        compiled.identity,
		Model:         modelVal,
		Content:       content,
		Tools:         tools,
		Parameters:    params,
		ClientOutput:  clientOut,
	}

	// Snapshot parameters & ClientOutput BEFORE ResolveRequestScope so mutating
	// callbacks cannot corrupt the baseline proof.
	origParamCopy := maps.Clone(params)
	origClientCopy := cloneClientOutputSnapshot(req.ClientOutput)
	// Resolve request scope if provided (matching finishDecodedRequest)
	sourceContext := &NativeRequestContext{Scope: options.Scope, Values: maps.Clone(options.Values), InterleavedThinking: options.InterleavedThinking}
	if options.ResolveRequestScope != nil {
		scope, err := options.ResolveRequestScope(req)
		if err != nil {
			return nil, true, err
		}
		options.Scope = scope
	}

	// Stamp provenance scope on Native + children
	if compiled.native.Preserve {
		req.Native = &Native{
			Source:         Provenance{Protocol: compiled.identity, Direction: DecodeRequest, Scope: options.Scope},
			Value:          input,
			RequestContext: sourceContext,
		}
		for i := range req.Content {
			if req.Content[i].Native != nil {
				req.Content[i].Native.Source.Scope = options.Scope
				src := req.Content[i].Native.Source
				req.Content[i].Source = &src
			}
		}
		for i := range req.Tools {
			if req.Tools[i].Native != nil {
				req.Tools[i].Native.Source.Scope = options.Scope
			}
		}
	}

	if options.ResolveRequestScope == nil || options.readOnlyScopeResolver {
		// Check if request satisfies clean same-protocol conversion invariants
		// (no tools, non-empty alternating system/developer/user/assistant text messages, not ending on assistant).
		cleanConv := len(tools) == 0 && len(content) > 0
		if cleanConv {
			seenNonSys := false
			var prevRole string
			for i := range content {
				m := &content[i]
				r := m.Role.raw
				if len(m.Children) != 1 || m.Children[0].Kind != TextNode || len(m.Children[0].Payload.raw) <= 2 ||
					len(m.Cache) != 0 || len(m.Resources) != 0 || len(m.Metadata) != 0 || len(m.ReasoningContent) != 0 {
					cleanConv = false
					break
				}
				if r == `"system"` || r == `"developer"` {
					if seenNonSys {
						cleanConv = false
						break
					}
				} else if r == `"user"` || r == `"assistant"` {
					seenNonSys = true
					if r == prevRole {
						cleanConv = false
						break
					}
					prevRole = r
				} else {
					cleanConv = false
					break
				}
			}
			if cleanConv && content[len(content)-1].Role.raw == `"assistant"` {
				cleanConv = false
			}
		}
		req.nativeProof = &nativeRequestProof{
			sourceHash:         compiled.hash,
			limits:             limits,
			origNodes:          nodes,
			origRaw:            spanIdentity(raw),
			origModel:          modelVal,
			origStream:         streamVal,
			modelSpan:          modelSpan,
			streamSpan:         streamSpan,
			hasStream:          hasStream,
			hasMaxTokens:       hasMaxTokens || hasMaxCompTokens,
			noUnknown:          true,
			cleanSameProtoConv: cleanConv,
			origContent:        req.Content,
			origTools:          req.Tools,
			origParams:         len(params),
			origParamMap:       origParamCopy,
			origClient:         origClientCopy,
		}
	}

	stampNativeWireProof(ctx, compiled, DecodeRequest, "generate", input, limits, options)
	return req, true, nil
}

func nativeDecodeOpenAIChatMessages(raw string, start, end int, limits Limits, nodes *int, identity Identity) ([]Node, bool) {
	if !checkNodeAndDepth(nodes, 2, limits) { // messages array
		return nil, false
	}
	i := skipJSONSpace(raw, start+1)
	if i >= end {
		return nil, false
	}
	if raw[i] == ']' {
		return []Node{}, i+1 == end && consumeNativeNode(nodes, limits)
	}
	// Estimate capacity to avoid slice reallocs on history256k
	est := 4
	if end-start > 16384 {
		est = 256
	}
	result := make([]Node, 0, est)
	idx := 0
	for {
		if i >= end || raw[i] != '{' || !checkNodeAndDepth(nodes, 3, limits) {
			return nil, false
		}
		msgStart := i
		var roleVal, contentVal Value
		var hasRole, hasContent bool
		msgEnd, ok := nativeScanObjectFields(raw, msgStart, func(mk string, mvs, mve int) bool {
			if !consumeNativeNode(nodes, limits) { // key
				return false
			}
			mv := raw[mvs:mve]
			switch mk {
			case "role":
				if hasRole {
					return false
				}
				roleStr, ok := NativeUnwrapPlainString(mv)
				if !ok || (roleStr != "system" && roleStr != "user" && roleStr != "assistant" && roleStr != "developer") || !consumeNativeNode(nodes, limits) {
					return false
				}
				roleVal = Value{raw: mv}
				hasRole = true
			case "content":
				if hasContent || raw[mvs] != '"' {
					return false
				}
				strEnd, plain, ok := NativeScanStringStrict(raw, mvs)
				if !ok || !plain || strEnd != mve || !consumeNativeNode(nodes, limits) {
					return false
				}
				contentVal = Value{raw: mv}
				hasContent = true
			default:
				return false
			}
			return true
		})
		if !ok || !hasRole || !hasContent || !consumeNativeNode(nodes, limits) { // '}'
			return nil, false
		}
		prov := Provenance{Protocol: identity, Direction: DecodeRequest, Path: "/messages/" + strconv.Itoa(idx)}
		msgNode := Node{
			Kind:     MessageNode,
			Role:     roleVal,
			Children: []Node{{Kind: TextNode, Payload: contentVal}},
			Native:   &Native{Source: prov, Value: Value{raw: raw[msgStart:msgEnd]}},
		}
		result = append(result, msgNode)
		idx++
		i = skipJSONSpace(raw, msgEnd)
		if i >= end {
			return nil, false
		}
		if raw[i] == ']' {
			return result, i+1 == end && consumeNativeNode(nodes, limits)
		}
		if raw[i] != ',' {
			return nil, false
		}
		i = skipJSONSpace(raw, i+1)
	}
}

func nativeDecodeOpenAIChatTools(raw string, start, end int, limits Limits, nodes *int, identity Identity) ([]Tool, bool) {
	if !checkNodeAndDepth(nodes, 2, limits) { // tools array
		return nil, false
	}
	i := skipJSONSpace(raw, start+1)
	if i >= end {
		return nil, false
	}
	if raw[i] == ']' {
		return nil, i+1 == end && consumeNativeNode(nodes, limits)
	}
	tools := make([]Tool, 0, 8)
	idx := 0
	for {
		if i >= end || raw[i] != '{' || !checkNodeAndDepth(nodes, 3, limits) {
			return nil, false
		}
		toolStart := i
		var hasType, hasFunc bool
		var nameVal, descVal, paramsVal, strictVal Value
		var hasName, hasStrict bool
		toolEnd, ok := nativeScanObjectFields(raw, toolStart, func(tk string, tvs, tve int) bool {
			if !consumeNativeNode(nodes, limits) { // key
				return false
			}
			tv := raw[tvs:tve]
			switch tk {
			case "type":
				if hasType || tv != `"function"` || !consumeNativeNode(nodes, limits) {
					return false
				}
				hasType = true
			case "function":
				if hasFunc || raw[tvs] != '{' || !checkNodeAndDepth(nodes, 4, limits) {
					return false
				}
				fEnd, fOk := nativeScanObjectFields(raw, tvs, func(fk string, fvs, fve int) bool {
					if !consumeNativeNode(nodes, limits) { // key
						return false
					}
					fv := raw[fvs:fve]
					switch fk {
					case "name":
						if hasName || !isNonEmptyPlainString(fv) || !consumeNativeNode(nodes, limits) {
							return false
						}
						nameVal = Value{raw: fv}
						hasName = true
					case "description":
						if !descVal.IsZero() {
							return false
						}
						if strEnd, plain, ok := NativeScanStringStrict(raw, fvs); !ok || !plain || strEnd != fve || !consumeNativeNode(nodes, limits) {
							return false
						}
						descVal = Value{raw: fv}
					case "parameters":
						if !paramsVal.IsZero() || raw[fvs] != '{' {
							return false
						}
						vEnd, ok := nativeScanValueStrict(raw, fvs, 4, limits, nodes)
						if !ok || vEnd != fve {
							return false
						}
						paramsVal = Value{raw: fv}
					case "strict":
						if hasStrict || (fv != "true" && fv != "false") || !consumeNativeNode(nodes, limits) {
							return false
						}
						strictVal = Value{raw: fv}
						hasStrict = true
					default:
						return false
					}
					return true
				})
				if !fOk || fEnd != tve || !consumeNativeNode(nodes, limits) { // function '}'
					return false
				}
				hasFunc = true
			default:
				return false
			}
			return true
		})
		if !ok || !hasType || !hasFunc || !hasName || !consumeNativeNode(nodes, limits) { // tool '}'
			return nil, false
		}
		var opts Object
		if hasStrict {
			opts = Object{"strict": strictVal}
		} else {
			opts = Object{"strictDefault": StringValue("disabled")}
		}
		prov := Provenance{Protocol: identity, Direction: DecodeRequest, Path: "/tools/" + strconv.Itoa(idx)}
		tools = append(tools, Tool{
			Kind:        FunctionTool,
			Name:        nameVal,
			Description: descVal,
			InputSchema: paramsVal,
			Options:     opts,
			Native:      &Native{Source: prov, Value: Value{raw: raw[toolStart:toolEnd]}},
		})
		idx++
		i = skipJSONSpace(raw, toolEnd)
		if i >= end {
			return nil, false
		}
		if raw[i] == ']' {
			return tools, i+1 == end && consumeNativeNode(nodes, limits)
		}
		if raw[i] != ',' {
			return nil, false
		}
		i = skipJSONSpace(raw, i+1)
	}
}

// NativeEncodeOpenAIChatRequest encodes *Request into OpenAI Chat Completions wire JSON.
// Uses O(1) model splicing on unmodified same-protocol requests and direct-to-[]byte
// encoding on cross-protocol requests.
func NativeEncodeOpenAIChatRequest(ctx context.Context, compiled *Compiled, request *Request, options EvaluationContext, cfg NativeRequestCodecConfig) (Value, bool, error) {
	if !NativeCanFastPath(ctx, options) {
		return Value{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return Value{}, true, err
	}
	limits := compiled.wireLimits(ctx, EncodeRequest)
	// Fast Path 1: Same-protocol O(1) model splice
	if span, newModel, ok := nativeCanSpliceRequest(request, compiled, limits, options, false); ok {
		spliced := NativeSpliceStringField(request.Native.Value.raw, span, newModel.raw)
		if spliced.Len() <= limits.BufferBytes {
			stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", spliced, limits, options)
			return spliced, true, nil
		}
	}
	// Fast Path 2: Same-protocol O(1) model splice + injected default stream=false
	if span, newModel, ok := nativeCanSpliceRequestWithStreamFalse(request, compiled, limits, options); ok {
		if spliced, ok := nativeSpliceModelAndAppendStreamFalse(request.Native.Value.raw, span, newModel.raw); ok && spliced.Len() <= limits.BufferBytes {
			stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", spliced, limits, options)
			return spliced, true, nil
		}
	}
	return Value{}, false, nil
}

// NativeDecodeOpenAIChatResponse decodes standard OpenAI Chat Completions responses
// in a single pass, recording modelSpan for O(1) same-protocol client alias splice.
func NativeDecodeOpenAIChatResponse(ctx context.Context, compiled *Compiled, input Value, options EvaluationContext, cfg NativeResponseCodecConfig) (*Response, bool, error) {
	if !NativeCanFastPath(ctx, options) {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	limits := compiled.wireLimits(ctx, DecodeResponse)
	raw := input.raw
	if len(raw) == 0 || len(raw) > limits.BufferBytes {
		return nil, false, nil
	}
	nodes := 0
	if !checkNodeAndDepth(&nodes, 1, limits) {
		return nil, false, nil
	}
	var (
		idVal, modelVal, createdVal, finishReasonVal, textVal        Value
		modelSpan                                                    [2]int
		hasID, hasModel, hasObject, hasCreated, hasChoices, hasUsage bool
		inTok, outTok, totTok                                        int64
		hasInTok, hasOutTok, hasTotTok                               bool
		msgRaw                                                       string
	)
	endPos, ok := nativeScanObjectFields(raw, 0, func(key string, vs, ve int) bool {
		if !consumeNativeNode(&nodes, limits) {
			return false
		}
		vraw := raw[vs:ve]
		switch key {
		case "id":
			if hasID || !isNonEmptyPlainString(vraw) || !consumeNativeNode(&nodes, limits) {
				return false
			}
			idVal = Value{raw: vraw}
			hasID = true
		case "model":
			if hasModel || !isNonEmptyPlainString(vraw) || !consumeNativeNode(&nodes, limits) {
				return false
			}
			modelVal = Value{raw: vraw}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case "object":
			if hasObject || vraw != `"chat.completion"` || !consumeNativeNode(&nodes, limits) {
				return false
			}
			hasObject = true
		case "created":
			if hasCreated {
				return false
			}
			if v, ok := NativeParseInt64(vraw); !ok || v < 0 || !consumeNativeNode(&nodes, limits) {
				return false
			}
			createdVal = Value{raw: vraw}
			hasCreated = true
		case "choices":
			if hasChoices || raw[vs] != '[' || !checkNodeAndDepth(&nodes, 2, limits) {
				return false
			}
			ci := skipJSONSpace(raw, vs+1)
			if ci >= ve || raw[ci] != '{' || !checkNodeAndDepth(&nodes, 3, limits) {
				return false
			}
			var hasIndex, hasMsg, hasFR, hasLogprobs bool
			cEnd, cOk := nativeScanObjectFields(raw, ci, func(ck string, cvs, cve int) bool {
				if !consumeNativeNode(&nodes, limits) {
					return false
				}
				cv := raw[cvs:cve]
				switch ck {
				case "index":
					if hasIndex || cv != "0" || !consumeNativeNode(&nodes, limits) {
						return false
					}
					hasIndex = true
				case "finish_reason":
					if hasFR {
						return false
					}
					if _, ok := NativeUnwrapPlainString(cv); !ok || !consumeNativeNode(&nodes, limits) {
						return false
					}
					finishReasonVal = Value{raw: cv}
					hasFR = true
				case "logprobs":
					if hasLogprobs || cv != "null" || !consumeNativeNode(&nodes, limits) {
						return false
					}
					hasLogprobs = true
				case "message":
					if hasMsg || raw[cvs] != '{' || !checkNodeAndDepth(&nodes, 4, limits) {
						return false
					}
					var hasMRole, hasMContent, hasRefusal bool
					mEnd, mOk := nativeScanObjectFields(raw, cvs, func(mk string, mvs, mve int) bool {
						if !consumeNativeNode(&nodes, limits) {
							return false
						}
						mv := raw[mvs:mve]
						switch mk {
						case "role":
							if hasMRole || mv != `"assistant"` || !consumeNativeNode(&nodes, limits) {
								return false
							}
							hasMRole = true
						case "content":
							if hasMContent || raw[mvs] != '"' {
								return false
							}
							if se, plain, ok := NativeScanStringStrict(raw, mvs); !ok || !plain || se != mve || !consumeNativeNode(&nodes, limits) {
								return false
							}
							textVal = Value{raw: mv}
							hasMContent = true
						case "refusal":
							if hasRefusal || mv != "null" || !consumeNativeNode(&nodes, limits) {
								return false
							}
							hasRefusal = true
						default:
							return false
						}
						return true
					})
					if !mOk || mEnd != cve || !hasMRole || !hasMContent || !consumeNativeNode(&nodes, limits) { // message '}'
						return false
					}
					msgRaw = raw[cvs:mEnd]
					hasMsg = true
				default:
					return false
				}
				return true
			})
			if !cOk || !hasIndex || !hasMsg || !hasFR || !consumeNativeNode(&nodes, limits) { // choice '}'
				return false
			}
			ci = skipJSONSpace(raw, cEnd)
			if ci >= ve || raw[ci] != ']' || ci+1 != ve || !consumeNativeNode(&nodes, limits) { // choices ']'
				return false
			}
			hasChoices = true
		case "usage":
			if hasUsage || raw[vs] != '{' || !checkNodeAndDepth(&nodes, 2, limits) {
				return false
			}
			uEnd, uOk := nativeScanObjectFields(raw, vs, func(uk string, uvs, uve int) bool {
				if !consumeNativeNode(&nodes, limits) {
					return false
				}
				uv := raw[uvs:uve]
				v, ok := NativeParseInt64(uv)
				if !ok || v < 0 || !consumeNativeNode(&nodes, limits) {
					return false
				}
				switch uk {
				case "prompt_tokens":
					if hasInTok {
						return false
					}
					inTok, hasInTok = v, true
				case "completion_tokens":
					if hasOutTok {
						return false
					}
					outTok, hasOutTok = v, true
				case "total_tokens":
					if hasTotTok {
						return false
					}
					totTok, hasTotTok = v, true
				default:
					return false
				}
				return true
			})
			if !uOk || uEnd != ve || !consumeNativeNode(&nodes, limits) { // usage '}'
				return false
			}
			hasUsage = true
		default:
			return false
		}
		return true
	})
	if !ok || skipJSONSpace(raw, endPos) != len(raw) || !consumeNativeNode(&nodes, limits) || !hasID || !hasModel || !hasObject || !hasCreated || !hasChoices {
		return nil, false, nil
	}

	var (
		usage    *Usage
		inOutSum int64
	)
	if hasUsage {
		if hasInTok && hasOutTok {
			var sumOK bool
			inOutSum, sumOK = safeAddNonNegativeInt64(inTok, outTok)
			if !sumOK {
				return nil, false, nil
			}
		}
		usage = &Usage{}
		if hasInTok {
			usage.Input = &Counter{Count: inTok, Origin: ObservedCount}
		}
		if hasOutTok {
			usage.Output = &Counter{Count: outTok, Origin: ObservedCount}
		}
		if hasTotTok {
			usage.Total = &Counter{Count: totTok, Origin: ObservedCount}
		} else if hasInTok && hasOutTok {
			usage.Total = &Counter{Count: inOutSum, Origin: InferredCount}
		}
	}
	attrs := Object{
		"finishReason": finishReasonVal,
		"created_at":   createdVal,
	}
	msgNode := Node{
		Kind:     MessageNode,
		Role:     StringValue("assistant"),
		Children: []Node{{Kind: TextNode, Payload: textVal}},
	}
	if compiled.native.Preserve {
		msgProv := Provenance{Protocol: compiled.identity, Direction: DecodeResponse, Path: "/choices/0/message", Scope: options.Scope}
		msgNode.Native = &Native{Source: msgProv, Value: Value{raw: msgRaw}}
		src := msgProv
		msgNode.Source = &src
	}
	resp := &Response{
		SchemaVersion: ProtocolCoreVersion,
		Source:        compiled.identity,
		ID:            idVal,
		Model:         modelVal,
		Status:        StringValue("completed"),
		Content:       []Node{msgNode},
		Usage:         usage,
		Attributes:    attrs,
	}
	if compiled.native.Preserve {
		resp.Native = &Native{
			Source: Provenance{Protocol: compiled.identity, Direction: DecodeResponse, Scope: options.Scope},
			Value:  input,
		}
	}
	attrsCopy := make(Object, len(attrs))
	for k, v := range attrs {
		attrsCopy[k] = v
	}
	cleanRespConv := finishReasonVal.raw == `"stop"` &&
		(!hasUsage || (hasInTok && hasOutTok && hasTotTok && totTok == inOutSum))
	resp.nativeProof = &nativeResponseProof{
		sourceHash:         compiled.hash,
		limits:             limits,
		origRaw:            spanIdentity(raw),
		origModel:          modelVal,
		origID:             idVal,
		origStatus:         resp.Status,
		modelSpan:          modelSpan,
		noUnknown:          true,
		cleanSameProtoConv: cleanRespConv,
		origContent:        resp.Content,
		origUsage:          cloneUsageSnapshot(resp.Usage),
		origAttrs:          attrsCopy,
	}
	stampNativeWireProof(ctx, compiled, DecodeResponse, "", input, limits, options)
	return resp, true, nil
}

// NativeEncodeOpenAIChatResponse encodes *Response into OpenAI Chat Completions wire JSON.
func NativeEncodeOpenAIChatResponse(ctx context.Context, compiled *Compiled, response *Response, options EvaluationContext, cfg NativeResponseCodecConfig) (Value, bool, error) {
	if !NativeCanFastPath(ctx, options) {
		return Value{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return Value{}, true, err
	}
	limits := compiled.wireLimits(ctx, EncodeResponse)
	// Fast Path 1: Same-protocol O(1) model splice (e.g. applyClientModelAlias on chat-short / history256k / tools32)
	if span, newModel, ok := nativeCanSpliceResponse(response, compiled, limits, options); ok {
		spliced := NativeSpliceStringField(response.Native.Value.raw, span, newModel.raw)
		if spliced.Len() <= limits.BufferBytes {
			stampNativeWireProof(ctx, compiled, EncodeResponse, "", spliced, limits, options)
			return spliced, true, nil
		}
	}
	// Fast Path 2: Cross-protocol direct-to-[]byte response encoding (e.g. chat-anthropic)
	if response == nil || response.SchemaVersion != ProtocolCoreVersion || !response.Error.IsZero() ||
		len(response.Metadata) != 0 || len(response.Content) != 1 || !response.Model.IsStringValue() || response.Model.raw == `""` {
		return Value{}, false, nil
	}
	if response.Native != nil && CanPreserveNative(response.Native.Source, compiled.target(EncodeResponse, options)) {
		return Value{}, false, nil
	}
	msg := &response.Content[0]
	if msg.Kind != MessageNode || msg.Role.raw != `"assistant"` || len(msg.Children) != 1 || hasUnsupportedAnthropicNodeMeta(*msg) {
		return Value{}, false, nil
	}
	child := &msg.Children[0]
	if child.Kind != TextNode || !child.Payload.IsStringValue() || hasUnsupportedAnthropicNodeMeta(*child) {
		return Value{}, false, nil
	}
	// Check attributes only contain standard finishReason / created_at
	var finishReason, createdAt Value
	for k, v := range response.Attributes {
		switch k {
		case "finishReason":
			finishReason = v
		case "created_at":
			createdAt = v
		default:
			return Value{}, false, nil
		}
	}
	if finishReason.IsZero() {
		finishReason = StringValue("stop")
	} else if !finishReason.IsStringValue() {
		return Value{}, false, nil
	}
	if createdAt.IsZero() {
		if options.operation == nil {
			return Value{}, false, nil
		}
		createdAt = options.operation.startedAt
	}
	if createdInt, ok := NativeParseInt64(createdAt.raw); !ok || createdInt < 0 {
		return Value{}, false, nil
	}
	idVal := response.ID
	if idVal.IsZero() {
		if options.operation == nil {
			return Value{}, false, nil
		}
		idVal = options.operation.id
	}
	if !idVal.IsStringValue() || idVal.raw == `""` {
		return Value{}, false, nil
	}
	// Usage check: only simple non-negative input/output/total without details/cache/attribution
	if u := response.Usage; u != nil {
		if len(u.Details) != 0 || u.CacheRead != nil || u.CacheCreation != nil ||
			!u.ExecutionSpeed.IsZero() || !u.Executions.IsZero() || !u.Attribution.IsZero() || !u.CacheBilling.IsZero() {
			return Value{}, false, nil
		}
		if (u.Input != nil && u.Input.Count < 0) || (u.Output != nil && u.Output.Count < 0) || (u.Total != nil && u.Total.Count < 0) {
			return Value{}, false, nil
		}
		if u.Input != nil && u.Output != nil {
			if _, ok := safeAddNonNegativeInt64(u.Input.Count, u.Output.Count); !ok {
				return Value{}, false, nil
			}
		}
	}
	// Check emitted depth (root -> choices -> choice -> message = 4) and node count before stamping wire proof.
	outNodes := 26
	if u := response.Usage; u != nil && (u.Input != nil || u.Output != nil || u.Total != nil) {
		outNodes += 3 // "usage", "{", "}"
		if u.Input != nil {
			outNodes += 2
		}
		if u.Output != nil {
			outNodes += 2
		}
		if u.Total != nil {
			outNodes += 2
		}
	}
	if limits.Depth < 4 || outNodes > limits.Nodes {
		return Value{}, false, nil
	}
	// Serialize in exact sorted key order matching encode-generated-response:
	// {"choices":[{"finish_reason":...,"index":0,"message":{"content":...,"role":"assistant"}}],"created":...,"id":...,"model":...,"object":"chat.completion","usage":{...}}
	buf := make([]byte, 0, 256+len(child.Payload.raw))
	buf = append(buf, `{"choices":[{"finish_reason":`...)
	buf = append(buf, finishReason.raw...)
	buf = append(buf, `,"index":0,"message":{"content":`...)
	buf = append(buf, child.Payload.raw...)
	buf = append(buf, `,"role":"assistant"}}],"created":`...)
	buf = append(buf, createdAt.raw...)
	buf = append(buf, `,"id":`...)
	buf = append(buf, idVal.raw...)
	buf = append(buf, `,"model":`...)
	buf = append(buf, response.Model.raw...)
	buf = append(buf, `,"object":"chat.completion"`...)
	if u := response.Usage; u != nil && (u.Input != nil || u.Output != nil || u.Total != nil) {
		buf = append(buf, `,"usage":{`...)
		first := true
		if u.Output != nil {
			buf = append(buf, `"completion_tokens":`...)
			buf = strconv.AppendInt(buf, u.Output.Count, 10)
			first = false
		}
		if u.Input != nil {
			if !first {
				buf = append(buf, ',')
			}
			buf = append(buf, `"prompt_tokens":`...)
			buf = strconv.AppendInt(buf, u.Input.Count, 10)
			first = false
		}
		if u.Total != nil {
			if !first {
				buf = append(buf, ',')
			}
			buf = append(buf, `"total_tokens":`...)
			buf = strconv.AppendInt(buf, u.Total.Count, 10)
		}
		buf = append(buf, '}')
	}
	buf = append(buf, '}')
	if len(buf) > limits.BufferBytes {
		return Value{}, false, nil
	}
	out := Value{raw: unsafe.String(unsafe.SliceData(buf), len(buf))}
	stampNativeWireProof(ctx, compiled, EncodeResponse, "", out, limits, options)
	return out, true, nil
}

// ============================================================================
// Anthropic Messages — Native Request & Response Codecs
// ============================================================================

// NativeDecodeAnthropicRequest decodes standard Anthropic Messages requests
// (including text, base64 images, tool_use, and tool_result blocks — e.g. image2)
// in ONE single SWAR pass.
func NativeDecodeAnthropicRequest(ctx context.Context, compiled *Compiled, input Value, options EvaluationContext, cfg NativeRequestCodecConfig) (*Request, bool, error) {
	if !NativeCanFastPath(ctx, options) || options.InterleavedThinking {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	limits := compiled.wireLimits(ctx, DecodeRequest)
	raw := input.raw
	if len(raw) == 0 || len(raw) > limits.BufferBytes {
		return nil, false, nil
	}
	nodes := 0
	if !checkNodeAndDepth(&nodes, 1, limits) {
		return nil, false, nil
	}
	var (
		modelVal, maxTokVal, streamVal, tempVal, topPVal, topKVal, systemVal Value
		modelSpan, streamSpan                                                [2]int
		hasModel, hasMessages, hasMaxTokens, hasStream, hasSystem            bool
		messagesStart, messagesEnd                                           int
		seenMask                                                             uint32
	)
	const (
		aBitModel uint32 = 1 << iota
		aBitMessages
		aBitMaxTokens
		aBitStream
		aBitTemp
		aBitTopP
		aBitTopK
		aBitSystem
	)
	endPos, ok := nativeScanObjectFields(raw, 0, func(key string, vs, ve int) bool {
		if !consumeNativeNode(&nodes, limits) {
			return false
		}
		vraw := raw[vs:ve]
		switch key {
		case "model":
			if seenMask&aBitModel != 0 || !isNonEmptyPlainString(vraw) || !consumeNativeNode(&nodes, limits) {
				return false
			}
			seenMask |= aBitModel
			modelVal = Value{raw: vraw}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case "messages":
			if seenMask&aBitMessages != 0 || raw[vs] != '[' {
				return false
			}
			seenMask |= aBitMessages
			messagesStart, messagesEnd = vs, ve
			hasMessages = true
		case "max_tokens":
			if seenMask&aBitMaxTokens != 0 {
				return false
			}
			seenMask |= aBitMaxTokens
			if _, ok := NativeParseInt64(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			maxTokVal = Value{raw: vraw}
			hasMaxTokens = true
		case "stream":
			if seenMask&aBitStream != 0 || (vraw != "true" && vraw != "false") || !consumeNativeNode(&nodes, limits) {
				return false
			}
			seenMask |= aBitStream
			streamVal = Value{raw: vraw}
			streamSpan = [2]int{vs, ve}
			hasStream = true
		case "temperature":
			if seenMask&aBitTemp != 0 {
				return false
			}
			seenMask |= aBitTemp
			if end, ok := nativeScanValueStrict(raw, vs, 1, limits, &nodes); !ok || end != ve || raw[vs] == '"' || raw[vs] == '{' || raw[vs] == '[' || vraw == "true" || vraw == "false" || vraw == "null" {
				return false
			}
			tempVal = Value{raw: vraw}
		case "top_p":
			if seenMask&aBitTopP != 0 {
				return false
			}
			seenMask |= aBitTopP
			if end, ok := nativeScanValueStrict(raw, vs, 1, limits, &nodes); !ok || end != ve || raw[vs] == '"' || raw[vs] == '{' || raw[vs] == '[' || vraw == "true" || vraw == "false" || vraw == "null" {
				return false
			}
			topPVal = Value{raw: vraw}
		case "top_k":
			if seenMask&aBitTopK != 0 {
				return false
			}
			seenMask |= aBitTopK
			if _, ok := NativeParseInt64(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			topKVal = Value{raw: vraw}
		case "system":
			if seenMask&aBitSystem != 0 || raw[vs] != '"' {
				return false
			}
			seenMask |= aBitSystem
			if se, plain, ok := NativeScanStringStrict(raw, vs); !ok || !plain || se != ve || !consumeNativeNode(&nodes, limits) {
				return false
			}
			systemVal = Value{raw: vraw}
			hasSystem = true
		default:
			return false
		}
		return true
	})
	if !ok || skipJSONSpace(raw, endPos) != len(raw) || !consumeNativeNode(&nodes, limits) || !hasModel || !hasMessages {
		return nil, false, nil
	}

	content, ok := nativeDecodeAnthropicMessages(raw, messagesStart, messagesEnd, hasSystem, systemVal, limits, &nodes, compiled.identity)
	if !ok {
		return nil, false, nil
	}

	params := make(Object, 4)
	if hasMaxTokens {
		params["max_output_tokens"] = maxTokVal
	}
	if hasStream {
		params["stream"] = streamVal
	}
	if !tempVal.IsZero() {
		params["temperature"] = tempVal
	}
	if !topPVal.IsZero() {
		params["top_p"] = topPVal
	}
	if !topKVal.IsZero() {
		params["top_k"] = topKVal
	}
	if len(params) == 0 {
		params = nil
	}

	req := &Request{
		SchemaVersion: ProtocolCoreVersion,
		Source:        compiled.identity,
		Model:         modelVal,
		Content:       content,
		Parameters:    params,
		ClientOutput: &ClientOutput{
			ResponsesStorage: &ResponsesStorageIntent{
				SourceCodec: "anthropic",
				Requested:   false,
				Effective:   false,
			},
		},
	}

	origParamCopy := maps.Clone(params)
	origClientCopy := cloneClientOutputSnapshot(req.ClientOutput)
	sourceContext := &NativeRequestContext{Scope: options.Scope, Values: maps.Clone(options.Values), InterleavedThinking: options.InterleavedThinking}
	if options.ResolveRequestScope != nil {
		scope, err := options.ResolveRequestScope(req)
		if err != nil {
			return nil, true, err
		}
		options.Scope = scope
	}
	if compiled.native.Preserve {
		req.Native = &Native{
			Source:         Provenance{Protocol: compiled.identity, Direction: DecodeRequest, Scope: options.Scope},
			Value:          input,
			RequestContext: sourceContext,
		}
		stampNativeNodeScope(req.Content, options.Scope)
	}
	if options.ResolveRequestScope == nil || options.readOnlyScopeResolver {
		// Check clean same-protocol Anthropic conversion invariants (e.g. image2):
		// hasMaxTokens, non-empty alternating user/assistant messages (optional leading system),
		// ending on user, no empty text/cache/resources/metadata.
		cleanAntConv := hasMaxTokens && len(req.Content) > 0
		if cleanAntConv {
			seenNonSys := false
			var prevRole string
			for i := range req.Content {
				m := &req.Content[i]
				r := m.Role.raw
				if len(m.Children) == 0 || len(m.Cache) != 0 || len(m.Resources) != 0 || len(m.Metadata) != 0 || len(m.ReasoningContent) != 0 {
					cleanAntConv = false
					break
				}
				for j := range m.Children {
					ch := &m.Children[j]
					if ch.Kind == TextNode && len(ch.Payload.raw) <= 2 {
						cleanAntConv = false
						break
					}
				}
				if !cleanAntConv {
					break
				}
				if r == `"system"` {
					if seenNonSys {
						cleanAntConv = false
						break
					}
				} else if r == `"user"` || r == `"assistant"` {
					seenNonSys = true
					if r == prevRole {
						cleanAntConv = false
						break
					}
					prevRole = r
				} else {
					cleanAntConv = false
					break
				}
			}
			if cleanAntConv && req.Content[len(req.Content)-1].Role.raw != `"user"` {
				cleanAntConv = false
			}
		}
		req.nativeProof = &nativeRequestProof{
			sourceHash:         compiled.hash,
			limits:             limits,
			origNodes:          nodes,
			origRaw:            spanIdentity(raw),
			origModel:          modelVal,
			origStream:         streamVal,
			modelSpan:          modelSpan,
			streamSpan:         streamSpan,
			hasStream:          hasStream,
			hasMaxTokens:       hasMaxTokens,
			noUnknown:          true,
			cleanSameProtoConv: cleanAntConv,
			origContent:        req.Content,
			origParams:         len(params),
			origParamMap:       origParamCopy,
			origClient:         origClientCopy,
		}
	}
	opName := ""
	if hasMaxTokens {
		opName = "generate"
	}
	stampNativeWireProof(ctx, compiled, DecodeRequest, opName, input, limits, options)
	return req, true, nil
}

func stampNativeNodeScope(nodes []Node, scope Scope) {
	for i := range nodes {
		if nodes[i].Native != nil {
			nodes[i].Native.Source.Scope = scope
			src := nodes[i].Native.Source
			nodes[i].Source = &src
		}
		if len(nodes[i].Children) > 0 {
			stampNativeNodeScope(nodes[i].Children, scope)
		}
	}
}

type anthropicToolLinkState struct {
	callNames   map[string]Value
	seenResults map[string]bool
}

func (state *anthropicToolLinkState) registerToolUse(roleRaw string, isNested bool, idVal, nameVal Value, limits Limits) bool {
	if isNested || roleRaw != `"assistant"` || idVal.raw == `""` || nameVal.raw == `""` {
		return false
	}
	if state.callNames == nil {
		state.callNames = make(map[string]Value, 4)
	}
	if _, duplicate := state.callNames[idVal.raw]; duplicate || len(state.callNames) >= limits.StateItems {
		return false
	}
	state.callNames[idVal.raw] = nameVal
	return true
}

func (state *anthropicToolLinkState) resolveToolResult(roleRaw string, isNested bool, toolUseIDVal Value) (Value, bool) {
	if isNested || roleRaw != `"user"` || toolUseIDVal.raw == `""` || state.callNames == nil {
		return Value{}, false
	}
	callName, defined := state.callNames[toolUseIDVal.raw]
	if !defined {
		return Value{}, false
	}
	if state.seenResults == nil {
		state.seenResults = make(map[string]bool, 4)
	}
	if state.seenResults[toolUseIDVal.raw] {
		return Value{}, false
	}
	state.seenResults[toolUseIDVal.raw] = true
	return callName, true
}

func nativeDecodeAnthropicMessages(raw string, start, end int, hasSystem bool, systemVal Value, limits Limits, nodes *int, identity Identity) ([]Node, bool) {
	if !checkNodeAndDepth(nodes, 2, limits) { // messages array
		return nil, false
	}
	result := make([]Node, 0, 8)
	if hasSystem {
		result = append(result, Node{
			Kind:     MessageNode,
			Role:     StringValue("system"),
			Children: []Node{{Kind: TextNode, Payload: systemVal}},
		})
	}
	i := skipJSONSpace(raw, start+1)
	if i >= end {
		return nil, false
	}
	if raw[i] == ']' {
		return result, i+1 == end && consumeNativeNode(nodes, limits)
	}
	var links anthropicToolLinkState
	msgIdx := 0
	for {
		if i >= end || raw[i] != '{' || !checkNodeAndDepth(nodes, 3, limits) {
			return nil, false
		}
		msgStart := i
		var roleVal Value
		var hasRole, hasContent bool
		var cStart, cEnd int
		msgEnd, ok := nativeScanObjectFields(raw, msgStart, func(mk string, mvs, mve int) bool {
			if !consumeNativeNode(nodes, limits) {
				return false
			}
			mv := raw[mvs:mve]
			switch mk {
			case "role":
				if hasRole {
					return false
				}
				rStr, ok := NativeUnwrapPlainString(mv)
				if !ok || (rStr != "user" && rStr != "assistant") || !consumeNativeNode(nodes, limits) {
					return false
				}
				roleVal = Value{raw: mv}
				hasRole = true
			case "content":
				if hasContent {
					return false
				}
				cStart, cEnd = mvs, mve
				hasContent = true
			default:
				return false
			}
			return true
		})
		if !ok || !hasRole || !hasContent || !consumeNativeNode(nodes, limits) { // message '}'
			return nil, false
		}
		var children []Node
		if raw[cStart] == '"' {
			se, plain, ok := NativeScanStringStrict(raw, cStart)
			if !ok || !plain || se != cEnd || !consumeNativeNode(nodes, limits) {
				return nil, false
			}
			children = []Node{{Kind: TextNode, Payload: Value{raw: raw[cStart:cEnd]}}}
		} else if raw[cStart] == '[' {
			var okB bool
			children, okB = nativeDecodeAnthropicBlocks(raw, cStart, cEnd, "/messages/"+strconv.Itoa(msgIdx)+"/content", roleVal.raw, false, 4, limits, nodes, identity, &links)
			if !okB {
				return nil, false
			}
		} else {
			return nil, false
		}
		msgProv := Provenance{Protocol: identity, Direction: DecodeRequest, Path: "/messages/" + strconv.Itoa(msgIdx)}
		result = append(result, Node{
			Kind:     MessageNode,
			Role:     roleVal,
			Children: children,
			Native:   &Native{Source: msgProv, Value: Value{raw: raw[msgStart:msgEnd]}},
		})
		msgIdx++
		i = skipJSONSpace(raw, msgEnd)
		if i >= end {
			return nil, false
		}
		if raw[i] == ']' {
			return result, i+1 == end && consumeNativeNode(nodes, limits)
		}
		if raw[i] != ',' {
			return nil, false
		}
		i = skipJSONSpace(raw, i+1)
	}
}

func nativeDecodeAnthropicBlocks(raw string, start, end int, pathPrefix, roleRaw string, isNestedInToolResult bool, depth int, limits Limits, nodes *int, identity Identity, links *anthropicToolLinkState) ([]Node, bool) {
	if !checkNodeAndDepth(nodes, depth, limits) { // blocks array
		return nil, false
	}
	i := skipJSONSpace(raw, start+1)
	if i >= end {
		return nil, false
	}
	if raw[i] == ']' {
		return []Node{}, i+1 == end && consumeNativeNode(nodes, limits)
	}
	blocks := make([]Node, 0, 4)
	blkIdx := 0
	for {
		if i >= end || raw[i] != '{' || !checkNodeAndDepth(nodes, depth+1, limits) {
			return nil, false
		}
		blkStart := i
		var blkType string
		var textVal, idVal, nameVal, inputVal, toolUseIDVal Value
		var srcMediaVal, srcDataVal Value
		var hasSrcBase64 bool
		var trContentStart, trContentEnd int
		var hasTRContent bool
		var fieldCount int
		blkEnd, ok := nativeScanObjectFields(raw, blkStart, func(bk string, bvs, bve int) bool {
			if !consumeNativeNode(nodes, limits) {
				return false
			}
			fieldCount++
			bv := raw[bvs:bve]
			switch bk {
			case "type":
				if blkType != "" {
					return false
				}
				t, ok := NativeUnwrapPlainString(bv)
				if !ok || !consumeNativeNode(nodes, limits) {
					return false
				}
				blkType = t
			case "text":
				if !textVal.IsZero() || raw[bvs] != '"' {
					return false
				}
				if se, plain, ok := NativeScanStringStrict(raw, bvs); !ok || !plain || se != bve || !consumeNativeNode(nodes, limits) {
					return false
				}
				textVal = Value{raw: bv}
			case "id":
				if !idVal.IsZero() {
					return false
				}
				if _, ok := NativeUnwrapPlainString(bv); !ok || !consumeNativeNode(nodes, limits) {
					return false
				}
				idVal = Value{raw: bv}
			case "name":
				if !nameVal.IsZero() {
					return false
				}
				if _, ok := NativeUnwrapPlainString(bv); !ok || !consumeNativeNode(nodes, limits) {
					return false
				}
				nameVal = Value{raw: bv}
			case "input":
				if !inputVal.IsZero() || raw[bvs] != '{' {
					return false
				}
				vEnd, ok := nativeScanValueStrict(raw, bvs, depth+1, limits, nodes)
				if !ok || vEnd != bve {
					return false
				}
				inputVal = Value{raw: bv}
			case "tool_use_id":
				if !toolUseIDVal.IsZero() {
					return false
				}
				if _, ok := NativeUnwrapPlainString(bv); !ok || !consumeNativeNode(nodes, limits) {
					return false
				}
				toolUseIDVal = Value{raw: bv}
			case "content":
				if hasTRContent {
					return false
				}
				trContentStart, trContentEnd = bvs, bve
				hasTRContent = true
			case "source":
				if hasSrcBase64 || raw[bvs] != '{' || !checkNodeAndDepth(nodes, depth+2, limits) {
					return false
				}
				var srcType string
				sEnd, sOk := nativeScanObjectFields(raw, bvs, func(sk string, svs, sve int) bool {
					if !consumeNativeNode(nodes, limits) {
						return false
					}
					sv := raw[svs:sve]
					switch sk {
					case "type":
						if srcType != "" {
							return false
						}
						t, ok := NativeUnwrapPlainString(sv)
						if !ok || t != "base64" || !consumeNativeNode(nodes, limits) {
							return false
						}
						srcType = t
					case "media_type":
						if !srcMediaVal.IsZero() {
							return false
						}
						if _, ok := NativeUnwrapPlainString(sv); !ok || !consumeNativeNode(nodes, limits) {
							return false
						}
						srcMediaVal = Value{raw: sv}
					case "data":
						if !srcDataVal.IsZero() || raw[svs] != '"' {
							return false
						}
						// Single SWAR pass over large base64 data!
						se, plain, ok := NativeScanStringStrict(raw, svs)
						if !ok || !plain || se != sve || !consumeNativeNode(nodes, limits) {
							return false
						}
						srcDataVal = Value{raw: sv}
					default:
						return false
					}
					return true
				})
				if !sOk || sEnd != bve || srcType != "base64" || srcMediaVal.IsZero() || srcDataVal.IsZero() || !consumeNativeNode(nodes, limits) { // source '}'
					return false
				}
				hasSrcBase64 = true
			default:
				return false
			}
			return true
		})
		if !ok || blkType == "" || !consumeNativeNode(nodes, limits) { // block '}'
			return nil, false
		}
		blkPath := pathPrefix + "/" + strconv.Itoa(blkIdx)
		prov := Provenance{Protocol: identity, Direction: DecodeRequest, Path: blkPath}
		nat := &Native{Source: prov, Value: Value{raw: raw[blkStart:blkEnd]}}
		switch blkType {
		case "text":
			if fieldCount != 2 || textVal.IsZero() {
				return nil, false
			}
			blocks = append(blocks, Node{Kind: TextNode, Payload: textVal, Native: nat})
		case "tool_use":
			if fieldCount != 4 || idVal.IsZero() || nameVal.IsZero() || inputVal.IsZero() {
				return nil, false
			}
			if !links.registerToolUse(roleRaw, isNestedInToolResult, idVal, nameVal, limits) {
				return nil, false
			}
			blocks = append(blocks, Node{
				Kind:   ToolCallNode,
				CallID: idVal,
				Name:   nameVal,
				Input:  &ToolInput{Kind: JSONInput, Value: inputVal},
				Native: nat,
			})
		case "tool_result":
			if fieldCount != 3 || toolUseIDVal.IsZero() || !hasTRContent {
				return nil, false
			}
			callName, ok := links.resolveToolResult(roleRaw, isNestedInToolResult, toolUseIDVal)
			if !ok {
				return nil, false
			}
			var trChildren []Node
			var trPayload Value
			if raw[trContentStart] == '"' {
				se, plain, ok := NativeScanStringStrict(raw, trContentStart)
				if !ok || !plain || se != trContentEnd || !consumeNativeNode(nodes, limits) {
					return nil, false
				}
				trPayload = Value{raw: raw[trContentStart:trContentEnd]}
			} else if raw[trContentStart] == '[' {
				var okC bool
				trChildren, okC = nativeDecodeAnthropicBlocks(raw, trContentStart, trContentEnd, blkPath+"/content", roleRaw, true, depth+2, limits, nodes, identity, links)
				if !okC {
					return nil, false
				}
				trPayload = Value{raw: raw[trContentStart:trContentEnd]}
			} else {
				return nil, false
			}
			blocks = append(blocks, Node{
				Kind:     ToolResultNode,
				CallID:   toolUseIDVal,
				Name:     callName,
				Payload:  trPayload,
				Children: trChildren,
				Native:   nat,
			})
		case "image":
			if fieldCount != 2 || !hasSrcBase64 {
				return nil, false
			}
			// Build {"data":...,"mime":...}
			pbuf := make([]byte, 0, len(`{"data":,"mime":}`)+len(srcDataVal.raw)+len(srcMediaVal.raw))
			pbuf = append(pbuf, `{"data":`...)
			pbuf = append(pbuf, srcDataVal.raw...)
			pbuf = append(pbuf, `,"mime":`...)
			pbuf = append(pbuf, srcMediaVal.raw...)
			pbuf = append(pbuf, '}')
			blocks = append(blocks, Node{
				Kind:    ImageNode,
				Payload: Value{raw: unsafe.String(unsafe.SliceData(pbuf), len(pbuf))},
				Native:  nat,
			})
		default:
			return nil, false
		}
		blkIdx++
		i = skipJSONSpace(raw, blkEnd)
		if i >= end {
			return nil, false
		}
		if raw[i] == ']' {
			return blocks, i+1 == end && consumeNativeNode(nodes, limits)
		}
		if raw[i] != ',' {
			return nil, false
		}
		i = skipJSONSpace(raw, i+1)
	}
}

// NativeEncodeAnthropicRequest encodes *Request into Anthropic Messages wire JSON.
// Fast Path 1: O(1) model splice on unmodified same-protocol requests (image2!).
// Fast Path 2: Single-pass direct-to-[]byte cross-protocol serializer (chat-anthropic!).
func NativeEncodeAnthropicRequest(ctx context.Context, compiled *Compiled, request *Request, options EvaluationContext, cfg NativeRequestCodecConfig) (Value, bool, error) {
	if !NativeCanFastPath(ctx, options) {
		return Value{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return Value{}, true, err
	}
	limits := compiled.wireLimits(ctx, EncodeRequest)
	// Fast Path 1: Same-protocol O(1) model splice (e.g. image2)
	if span, newModel, ok := nativeCanSpliceRequest(request, compiled, limits, options, cfg.RequiresMaxTokens); ok {
		spliced := NativeSpliceStringField(request.Native.Value.raw, span, newModel.raw)
		if spliced.Len() <= limits.BufferBytes {
			stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", spliced, limits, options)
			return spliced, true, nil
		}
	}
	// Fast Path 2: Cross-protocol direct-to-[]byte serializer (e.g. chat-anthropic)
	if request == nil || request.SchemaVersion != ProtocolCoreVersion || !request.Model.IsStringValue() || request.Model.raw == `""` ||
		len(request.Tools) != 0 || !request.ToolChoice.IsZero() || request.Reasoning != nil ||
		len(request.Cache) != 0 || len(request.Resources) != 0 || len(request.Content) == 0 {
		return Value{}, false, nil
	}
	if request.Native != nil && CanPreserveNative(request.Native.Source, compiled.target(EncodeRequest, options)) {
		return Value{}, false, nil
	}
	if co := request.ClientOutput; co != nil {
		if co.RequireContinuationState || !co.RawStreamOptions.IsZero() || co.IncludeUsage != nil {
			return Value{}, false, nil
		}
		if rs := co.ResponsesStorage; rs != nil && (rs.Requested || rs.Effective || rs.RequestedUnknown || rs.EffectiveUnknown) {
			return Value{}, false, nil
		}
	}
	// Validate parameters: only max_output_tokens, stream, temperature, top_p, top_k
	var maxTok, streamVal, tempVal, topPVal, topKVal Value
	for k, v := range request.Parameters {
		switch k {
		case "max_output_tokens":
			if _, ok := NativeParseInt64(v.raw); !ok {
				return Value{}, false, nil
			}
			maxTok = v
		case "stream":
			if v.raw != "true" && v.raw != "false" {
				return Value{}, false, nil
			}
			streamVal = v
		case "temperature":
			tempVal = v
		case "top_p":
			topPVal = v
		case "top_k":
			topKVal = v
		default:
			return Value{}, false, nil
		}
	}
	if cfg.RequiresMaxTokens && maxTok.IsZero() {
		return Value{}, false, nil
	}
	// Separate optional leading system messages from user/assistant text messages.
	// Anthropic's request-system-layout-valid only accepts canonical "system" role
	// here; "developer" must fall through to the VM so conversion/layout rules apply.
	var systemParts []Value
	msgStart := 0
	for msgStart < len(request.Content) {
		n := &request.Content[msgStart]
		if n.Kind != MessageNode || n.Role.raw != `"system"` {
			break
		}
		if len(n.Children) != 1 || n.Children[0].Kind != TextNode || !n.Children[0].Payload.IsStringValue() ||
			hasUnsupportedAnthropicNodeMeta(*n) || hasUnsupportedAnthropicNodeMeta(n.Children[0]) {
			return Value{}, false, nil
		}
		systemParts = append(systemParts, n.Children[0].Payload)
		msgStart++
	}
	if msgStart >= len(request.Content) {
		return Value{}, false, nil
	}
	// Verify all remaining messages are plain user/assistant text messages
	estBytes := 128
	for i := msgStart; i < len(request.Content); i++ {
		n := &request.Content[i]
		if n.Kind != MessageNode || (n.Role.raw != `"user"` && n.Role.raw != `"assistant"`) ||
			len(n.Children) != 1 || n.Children[0].Kind != TextNode || !n.Children[0].Payload.IsStringValue() ||
			hasUnsupportedAnthropicNodeMeta(*n) || hasUnsupportedAnthropicNodeMeta(n.Children[0]) {
			return Value{}, false, nil
		}
		estBytes += 48 + len(n.Children[0].Payload.raw)
	}
	if len(systemParts) > 1 {
		return Value{}, false, nil
	}
	// Check emitted depth (root -> messages -> msg -> content -> block = 5) and exact node count.
	outNodes := 7 + (len(request.Content)-msgStart)*13 // { } "messages" [ ] "model" v + 13 per message
	if !maxTok.IsZero() {
		outNodes += 2
	}
	if !streamVal.IsZero() {
		outNodes += 2
	}
	if len(systemParts) == 1 {
		outNodes += 9 // "system" [ { "text" v "type" "text" } ]
	}
	if !tempVal.IsZero() {
		outNodes += 2
	}
	if !topKVal.IsZero() {
		outNodes += 2
	}
	if !topPVal.IsZero() {
		outNodes += 2
	}
	if limits.Depth < 5 || outNodes > limits.Nodes {
		return Value{}, false, nil
	}
	// Emit in exact sorted key order: max_tokens, messages, model, stream, system, temperature, top_k, top_p
	buf := make([]byte, 0, estBytes)
	buf = append(buf, '{')
	first := true
	addKey := func(k string) {
		if !first {
			buf = append(buf, ',')
		}
		first = false
		buf = append(buf, '"')
		buf = append(buf, k...)
		buf = append(buf, `":`...)
	}
	if !maxTok.IsZero() {
		addKey("max_tokens")
		buf = append(buf, maxTok.raw...)
	}
	addKey("messages")
	buf = append(buf, '[')
	for i := msgStart; i < len(request.Content); i++ {
		if i > msgStart {
			buf = append(buf, ',')
		}
		n := &request.Content[i]
		buf = append(buf, `{"content":[{"text":`...)
		buf = append(buf, n.Children[0].Payload.raw...)
		buf = append(buf, `,"type":"text"}],"role":`...)
		buf = append(buf, n.Role.raw...)
		buf = append(buf, '}')
	}
	buf = append(buf, ']')
	addKey("model")
	buf = append(buf, request.Model.raw...)
	if !streamVal.IsZero() {
		addKey("stream")
		buf = append(buf, streamVal.raw...)
	}
	if len(systemParts) == 1 {
		addKey("system")
		buf = append(buf, `[{"text":`...)
		buf = append(buf, systemParts[0].raw...)
		buf = append(buf, `,"type":"text"}]`...)
	}
	if !tempVal.IsZero() {
		addKey("temperature")
		buf = append(buf, tempVal.raw...)
	}
	if !topKVal.IsZero() {
		addKey("top_k")
		buf = append(buf, topKVal.raw...)
	}
	if !topPVal.IsZero() {
		addKey("top_p")
		buf = append(buf, topPVal.raw...)
	}
	buf = append(buf, '}')
	if len(buf) > limits.BufferBytes {
		return Value{}, false, nil
	}
	out := Value{raw: unsafe.String(unsafe.SliceData(buf), len(buf))}
	stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", out, limits, options)
	return out, true, nil
}

// NativeDecodeAnthropicResponse decodes standard Anthropic Messages responses
// in a single pass, recording modelSpan for O(1) same-protocol client alias splice.
func NativeDecodeAnthropicResponse(ctx context.Context, compiled *Compiled, input Value, options EvaluationContext, cfg NativeResponseCodecConfig) (*Response, bool, error) {
	if !NativeCanFastPath(ctx, options) {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	limits := compiled.wireLimits(ctx, DecodeResponse)
	raw := input.raw
	if len(raw) == 0 || len(raw) > limits.BufferBytes {
		return nil, false, nil
	}
	nodes := 0
	if !checkNodeAndDepth(&nodes, 1, limits) {
		return nil, false, nil
	}
	var (
		idVal, modelVal, stopReasonVal, textVal                             Value
		modelSpan                                                           [2]int
		hasID, hasModel, hasType, hasRole, hasStopSeq, hasContent, hasUsage bool
		inTok, outTok                                                       int64
		hasInTok, hasOutTok                                                 bool
		textBlockRaw                                                        string
	)
	endPos, ok := nativeScanObjectFields(raw, 0, func(key string, vs, ve int) bool {
		if !consumeNativeNode(&nodes, limits) {
			return false
		}
		vraw := raw[vs:ve]
		switch key {
		case "id":
			if hasID || !isNonEmptyPlainString(vraw) || !consumeNativeNode(&nodes, limits) {
				return false
			}
			idVal = Value{raw: vraw}
			hasID = true
		case "model":
			if hasModel || !isNonEmptyPlainString(vraw) || !consumeNativeNode(&nodes, limits) {
				return false
			}
			modelVal = Value{raw: vraw}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case "type":
			if hasType || vraw != `"message"` || !consumeNativeNode(&nodes, limits) {
				return false
			}
			hasType = true
		case "role":
			if hasRole || vraw != `"assistant"` || !consumeNativeNode(&nodes, limits) {
				return false
			}
			hasRole = true
		case "stop_reason":
			if !stopReasonVal.IsZero() {
				return false
			}
			if vraw != "null" {
				if _, ok := NativeUnwrapPlainString(vraw); !ok {
					return false
				}
			}
			if !consumeNativeNode(&nodes, limits) {
				return false
			}
			stopReasonVal = Value{raw: vraw}
		case "stop_sequence":
			if hasStopSeq || vraw != "null" || !consumeNativeNode(&nodes, limits) {
				return false
			}
			hasStopSeq = true
		case "content":
			if hasContent || raw[vs] != '[' || !checkNodeAndDepth(&nodes, 2, limits) {
				return false
			}
			ci := skipJSONSpace(raw, vs+1)
			if ci >= ve || raw[ci] != '{' || !checkNodeAndDepth(&nodes, 3, limits) {
				return false
			}
			blkStart := ci
			var hasBT, hasBText bool
			cEnd, cOk := nativeScanObjectFields(raw, ci, func(ck string, cvs, cve int) bool {
				if !consumeNativeNode(&nodes, limits) {
					return false
				}
				cv := raw[cvs:cve]
				switch ck {
				case "type":
					if hasBT || cv != `"text"` || !consumeNativeNode(&nodes, limits) {
						return false
					}
					hasBT = true
				case "text":
					if hasBText || raw[cvs] != '"' {
						return false
					}
					if se, plain, ok := NativeScanStringStrict(raw, cvs); !ok || !plain || se != cve || !consumeNativeNode(&nodes, limits) {
						return false
					}
					textVal = Value{raw: cv}
					hasBText = true
				default:
					return false
				}
				return true
			})
			if !cOk || !hasBT || !hasBText || !consumeNativeNode(&nodes, limits) { // block '}'
				return false
			}
			textBlockRaw = raw[blkStart:cEnd]
			ci = skipJSONSpace(raw, cEnd)
			if ci >= ve || raw[ci] != ']' || ci+1 != ve || !consumeNativeNode(&nodes, limits) { // content ']'
				return false
			}
			hasContent = true
		case "usage":
			if hasUsage || raw[vs] != '{' || !checkNodeAndDepth(&nodes, 2, limits) {
				return false
			}
			uEnd, uOk := nativeScanObjectFields(raw, vs, func(uk string, uvs, uve int) bool {
				if !consumeNativeNode(&nodes, limits) {
					return false
				}
				uv := raw[uvs:uve]
				v, ok := NativeParseInt64(uv)
				if !ok || v < 0 || !consumeNativeNode(&nodes, limits) {
					return false
				}
				switch uk {
				case "input_tokens":
					if hasInTok {
						return false
					}
					inTok, hasInTok = v, true
				case "output_tokens":
					if hasOutTok {
						return false
					}
					outTok, hasOutTok = v, true
				default:
					return false
				}
				return true
			})
			if !uOk || uEnd != ve || !consumeNativeNode(&nodes, limits) { // usage '}'
				return false
			}
			hasUsage = true
		default:
			return false
		}
		return true
	})
	if !ok || skipJSONSpace(raw, endPos) != len(raw) || !consumeNativeNode(&nodes, limits) || !hasID || !hasModel || !hasType || !hasRole || !hasContent || !hasUsage || !hasInTok || !hasOutTok {
		return nil, false, nil
	}

	totalTok, sumOK := safeAddNonNegativeInt64(inTok, outTok)
	if !sumOK {
		return nil, false, nil
	}
	usage := &Usage{
		Input:   &Counter{Count: inTok, Origin: ObservedCount},
		Output:  &Counter{Count: outTok, Origin: ObservedCount},
		Total:   &Counter{Count: totalTok, Origin: InferredCount},
		Details: map[string]Counter{"uncached_input_tokens": {Count: inTok, Origin: ObservedCount}},
	}
	var attrs Object
	if !stopReasonVal.IsZero() {
		mapped := stopReasonVal
		switch stopReasonVal.raw {
		case `"end_turn"`, `"stop_sequence"`:
			mapped = StringValue("stop")
		case `"max_tokens"`:
			mapped = StringValue("length")
		case `"tool_use"`:
			mapped = StringValue("tool_calls")
		}
		attrs = Object{"finishReason": mapped}
	}
	blkProv := Provenance{Protocol: compiled.identity, Direction: DecodeResponse, Path: "/content/0", Scope: options.Scope}
	textNode := Node{
		Kind:    TextNode,
		Payload: textVal,
	}
	if compiled.native.Preserve {
		textNode.Native = &Native{Source: blkProv, Value: Value{raw: textBlockRaw}}
		src := blkProv
		textNode.Source = &src
	}
	resp := &Response{
		SchemaVersion: ProtocolCoreVersion,
		Source:        compiled.identity,
		ID:            idVal,
		Model:         modelVal,
		Status:        StringValue("completed"),
		Content: []Node{{
			Kind:     MessageNode,
			Role:     StringValue("assistant"),
			Children: []Node{textNode},
		}},
		Usage:      usage,
		Attributes: attrs,
	}
	if compiled.native.Preserve {
		resp.Native = &Native{
			Source: Provenance{Protocol: compiled.identity, Direction: DecodeResponse, Scope: options.Scope},
			Value:  input,
		}
	}
	var attrsCopy Object
	if len(attrs) > 0 {
		attrsCopy = make(Object, len(attrs))
		for k, v := range attrs {
			attrsCopy[k] = v
		}
	}
	cleanAntRespConv := stopReasonVal.raw == `"end_turn"`
	resp.nativeProof = &nativeResponseProof{
		sourceHash:         compiled.hash,
		limits:             limits,
		origRaw:            spanIdentity(raw),
		origModel:          modelVal,
		origID:             idVal,
		origStatus:         resp.Status,
		modelSpan:          modelSpan,
		noUnknown:          true,
		cleanSameProtoConv: cleanAntRespConv,
		origContent:        resp.Content,
		origUsage:          cloneUsageSnapshot(resp.Usage),
		origAttrs:          attrsCopy,
	}
	stampNativeWireProof(ctx, compiled, DecodeResponse, "", input, limits, options)
	return resp, true, nil
}

// NativeEncodeAnthropicResponse encodes *Response into Anthropic Messages wire JSON.
func NativeEncodeAnthropicResponse(ctx context.Context, compiled *Compiled, response *Response, options EvaluationContext, cfg NativeResponseCodecConfig) (Value, bool, error) {
	if !NativeCanFastPath(ctx, options) {
		return Value{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return Value{}, true, err
	}
	limits := compiled.wireLimits(ctx, EncodeResponse)
	if span, newModel, ok := nativeCanSpliceResponse(response, compiled, limits, options); ok {
		spliced := NativeSpliceStringField(response.Native.Value.raw, span, newModel.raw)
		if spliced.Len() <= limits.BufferBytes {
			stampNativeWireProof(ctx, compiled, EncodeResponse, "", spliced, limits, options)
			return spliced, true, nil
		}
	}
	return Value{}, false, nil
}

// --- native_codec_streams.go ---

func NativeDecodeAnthropicStreamFrame(ctx context.Context, v *WireStreamValidation, frame Value, options EvaluationContext, cfg NativeAnthropicStreamConfig) (*EventFrame, bool, error) {
	if !NativeCanFastPath(ctx, options) || v.packageStream == nil || v.deliveryAborted || v.packageStream.hasRejectedFrame {
		return nil, false, nil
	}
	if options.Scope != v.options.Scope || options.State == nil {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	ps := v.packageStream
	if !ps.accepted.hasStarted || ps.accepted.isTerminal {
		return nil, false, nil
	}
	raw := frame.raw
	limits := v.compiled.wireLimits(ctx, DecodeEvent)
	if len(raw) == 0 || len(raw) > limits.BufferBytes {
		return nil, false, nil
	}
	// Quick scan for {"type":"content_block_delta","index":N,"delta":{"type":"text_delta"|"thinking_delta"|"input_json_delta",...}}
	var (
		hasType, hasIndex, hasDelta bool
		indexVal                    int64
		indexRaw                    string
		textRaw                     string
		textPlain                   bool
		deltaKind                   NativeReceiptKind
		fieldCount                  int
	)
	endPos, ok := nativeScanObjectFields(raw, 0, func(k string, vs, ve int) bool {
		fieldCount++
		vr := raw[vs:ve]
		switch k {
		case "type":
			if hasType || vr != `"content_block_delta"` {
				return false
			}
			hasType = true
		case "index":
			if hasIndex {
				return false
			}
			n, ok := NativeParseInt64(vr)
			if !ok || n < 0 {
				return false
			}
			indexVal = n
			indexRaw = vr
			hasIndex = true
		case "delta":
			if hasDelta || raw[vs] != '{' {
				return false
			}
			var (
				deltaTypeRaw string
				payloadKey   string
				dFields      int
			)
			dEnd, dOk := nativeScanObjectFields(raw, vs, func(dk string, dvs, dve int) bool {
				dFields++
				dv := raw[dvs:dve]
				switch dk {
				case "type":
					if deltaTypeRaw != "" {
						return false
					}
					deltaTypeRaw = dv
				case "text", "thinking", "partial_json":
					if payloadKey != "" || raw[dvs] != '"' {
						return false
					}
					se, plain, ok := NativeScanStringStrict(raw, dvs)
					if !ok || se != dve {
						return false
					}
					payloadKey = dk
					textRaw = dv
					textPlain = plain
				default:
					return false
				}
				return true
			})
			if !dOk || dEnd != ve || dFields != 2 {
				return false
			}
			switch {
			case deltaTypeRaw == `"text_delta"` && payloadKey == "text":
				deltaKind = NativeReceiptAnthropicTextDelta
			case deltaTypeRaw == `"thinking_delta"` && payloadKey == "thinking":
				deltaKind = NativeReceiptAnthropicThinkingDelta
			case deltaTypeRaw == `"input_json_delta"` && payloadKey == "partial_json":
				deltaKind = NativeReceiptAnthropicToolInputDelta
			default:
				return false
			}
			hasDelta = true
		default:
			return false
		}
		return true
	})
	if !ok || !hasType || !hasIndex || !hasDelta || fieldCount != 3 || skipJSONSpace(raw, endPos) != len(raw) {
		return nil, false, nil
	}
	wantEnt := -1
	switch deltaKind {
	case NativeReceiptAnthropicTextDelta:
		wantEnt = cfg.DecodeEntTextBlock
	case NativeReceiptAnthropicThinkingDelta:
		wantEnt = cfg.DecodeEntThinkingBlock
	case NativeReceiptAnthropicToolInputDelta:
		wantEnt = cfg.DecodeEntToolUseBlock
	}
	if wantEnt < 0 {
		return nil, false, nil
	}
	// Unwrap text string (fast zero-alloc when plain)
	var textStr string
	if textPlain {
		textStr = textRaw[1 : len(textRaw)-1]
	} else {
		var err error
		textStr, err = readString(Value{raw: textRaw})
		if err != nil {
			return nil, false, nil
		}
	}
	// Verify wire stream entity state: matching open block at cfg.DecodeNSContentBlk
	if cfg.DecodeNSContentBlk >= len(ps.entities) {
		return nil, false, nil
	}
	entity := ps.entities[cfg.DecodeNSContentBlk][indexRaw]
	if entity == nil || entity.definition != wantEnt || entity.isFinished || entity.sealed {
		return nil, false, nil
	}
	// Verify decoder packageState already initialized for this stream & has items[indexRaw]
	key := executionStateKey{compiled: v.compiled, direction: DecodeEvent}
	prevState := options.State.packageStates[key]
	if prevState == nil || prevState.scope != options.Scope || len(prevState.slotRegions) != 0 {
		return nil, false, nil
	}
	if cfg.DecodeSlotResponse >= len(prevState.slots) || cfg.DecodeIdxItems >= len(prevState.indexes) {
		return nil, false, nil
	}
	respIDVal := prevState.slots[cfg.DecodeSlotResponse]
	if respIDVal.IsZero() {
		return nil, false, nil
	}
	itemRec, exists := prevState.indexes[cfg.DecodeIdxItems][indexRaw]
	if !exists || itemRec.IsZero() {
		return nil, false, nil
	}
	// Extract position from itemRec (e.g. {"node":...,"position":0})
	pos, posOK := nativeExtractIntField(itemRec.raw, "position")
	if !posOK || pos < 0 {
		return nil, false, nil
	}
	// All preconditions verified! Now atomically advance packageStreamValidation:
	if deltaKind == NativeReceiptAnthropicToolInputDelta {
		replacesPlaceholder := entity.isPlaceholder && textStr != ""
		addedBytes := len(textStr)
		if replacesPlaceholder {
			addedBytes -= entity.json.Len()
		}
		if err := ps.checkRetainedState(ps.identityBytes, ps.snapshotBytes+addedBytes, anthropicToolInputDeltaPath); err != nil {
			return nil, false, nil
		}
		if replacesPlaceholder {
			ps.bufferedBytes -= entity.json.Len()
			entity.json.Reset()
			entity.isPlaceholder = false
		}
		entity.json.WriteString(textStr)
		ps.bufferedBytes += len(textStr)
	} else {
		entity.text.Append(textStr)
	}
	ps.frameNumber++
	ps.frameClass = wireFrameOrdinary
	ps.hasPendingDelivery = false
	ps.frameHadResponse = ps.accepted.hasStarted
	ps.frameResponseID = ps.accepted.responseID
	ps.frameHasSequence = false
	ps.frameSequence = ps.accepted.sequence
	if err := ps.commitRetention(); err != nil {
		return nil, true, v.annotatePackageFailure(v.rejectPackageFrame(ps.issue("/state", "stream owners exceed their shared budget", err)))
	}
	// Build exact Core2 Event (matching anthropic decode_event program for text_delta)
	posInt := int(pos)
	var itemIDStr string
	if indexVal == 0 {
		itemIDStr = `"item:0"`
	} else {
		itemIDStr = `"item:` + indexRaw + `"`
	}
	ev := Event{
		SchemaVersion: ProtocolCoreVersion,
		Source:        v.compiled.identity,
		Type:          ItemDelta,
		ResponseID:    respIDVal,
		ParentID:      Value{raw: `"message"`},
		ItemID:        Value{raw: itemIDStr},
		Index:         &posInt,
		Delta:         Value{raw: textRaw},
		nativeDecoded: true,
	}
	ef := &EventFrame{
		Events:      []Event{ev},
		encoderHash: v.compiled.mappings[EncodeEvent].definitionHash,
		decoderHash: v.compiled.mappings[DecodeEvent].definitionHash,
	}
	if v.compiled.native.Preserve && !options.skipNativeFrame {
		ef.native = &Native{
			Source: Provenance{Protocol: v.compiled.identity, Direction: DecodeEvent, Scope: options.Scope},
			Value:  frame,
		}
		ef.nativeCleanDelta = true
		ef.nativeOrigEvent = ev
	}
	return ef, true, nil
}

// ============================================================================
// OpenAI Chat Completions — Native Stream Delta Encoder + Delivery Receipt
// ============================================================================

// nativeScanOpenAIChatTextDeltaWire validates that raw is exactly the chat
// chunk the encode hook can take responsibility for: one choice at index 0
// whose delta carries only a content string, a null finish reason at most,
// and no unknown keys at any level. The encode hook uses it on a
// proven-equivalent native replay frame; the fixed receipt constants are
// accurate only for this shape, and every other frame is left to the mapping.
func nativeScanOpenAIChatTextDeltaWire(raw string) bool {
	var hasObj, hasChoices bool
	endPos, ok := nativeScanObjectFields(raw, 0, func(k string, vs, ve int) bool {
		vr := raw[vs:ve]
		switch k {
		case "object":
			if hasObj || vr != `"chat.completion.chunk"` {
				return false
			}
			hasObj = true
		case "choices":
			if hasChoices || raw[vs] != '[' {
				return false
			}
			ci := skipJSONSpace(raw, vs+1)
			if ci >= ve || raw[ci] != '{' {
				return false
			}
			var hasIdx, hasFR, hasDelta bool
			cEnd, cOk := nativeScanObjectFields(raw, ci, func(ck string, cvs, cve int) bool {
				cv := raw[cvs:cve]
				switch ck {
				case "index":
					if hasIdx || cv != "0" {
						return false
					}
					hasIdx = true
				case "finish_reason":
					if hasFR || cv != "null" {
						return false
					}
					hasFR = true
				case "delta":
					if hasDelta || raw[cvs] != '{' {
						return false
					}
					var hasContent bool
					var dFields int
					dEnd, dOk := nativeScanObjectFields(raw, cvs, func(dk string, dvs, dve int) bool {
						dFields++
						if dk != "content" || hasContent || raw[dvs] != '"' {
							return false
						}
						se, _, sOK := NativeScanStringStrict(raw, dvs)
						if !sOK || se != dve {
							return false
						}
						hasContent = true
						return true
					})
					if !dOk || dEnd != cve || !hasContent || dFields != 1 {
						return false
					}
					hasDelta = true
				default:
					return false
				}
				return true
			})
			if !cOk || !hasIdx || !hasDelta {
				return false
			}
			ci = skipJSONSpace(raw, cEnd)
			if ci >= ve || raw[ci] != ']' || ci+1 != ve {
				return false
			}
			hasChoices = true
		case "id", "model", "created":
			// Envelope keys the receipt does not depend on.
		default:
			return false
		}
		return true
	})
	return ok && hasObj && hasChoices && skipJSONSpace(raw, endPos) == len(raw)
}

// NativeEncodeOpenAIChatStreamEvent encodes steady-state ItemDelta text events
// directly into OpenAI Chat Completions SSE JSON bytes, advancing package state,
// text/position trackers, and semanticRanges in native Go, and recording a
// NativeEventDeliveryReceipt so ConsumeTransformed skips re-parsing JSON.
func NativeEncodeOpenAIChatStreamEvent(ctx context.Context, compiled *Compiled, event *Event, options EvaluationContext, cfg NativeOpenAIChatStreamConfig) ([]Value, bool, error) {
	if !NativeCanFastPath(ctx, options) || event == nil || options.State == nil {
		return nil, false, nil
	}
	if event.Type != ItemDelta || event.SchemaVersion != ProtocolCoreVersion ||
		event.Native != nil || event.Item != nil || event.Response != nil || event.Request != nil ||
		event.Usage != nil || event.Media != nil || !event.Error.IsZero() || event.Unmapped != nil ||
		len(event.Metadata) != 0 || event.Collection != "" || event.rangeOrigin != nil ||
		event.omittedAuxiliary != nil || event.omittedControl != nil || event.auxiliary != nil || event.controlReceipt != nil {
		return nil, false, nil
	}
	if !event.Delta.IsStringValue() || event.ItemID.IsZero() {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	limits := compiled.wireLimits(ctx, EncodeEvent)
	if len(event.Delta.raw) > limits.BufferBytes {
		return nil, false, nil
	}
	if !options.observedNativeFrame.IsZero() && options.observedNativeFrame.Len() <= limits.BufferBytes {
		// Same-protocol clean replay: the conversion already proved this event
		// is the frame's exact meaning, so the emission must be the frame
		// itself and the encoder state — which pure replay never initializes —
		// has nothing to add. The scan pins the receipt's fixed shape; every
		// other frame is left to the mapping, whose verbatim replay emits the
		// same bytes without a receipt.
		if !nativeScanOpenAIChatTextDeltaWire(options.observedNativeFrame.raw) {
			return nil, false, nil
		}
		// The trackers keep digests, not text, so plain deltas borrow the frame.
		textStr, textPlain := NativeUnwrapPlainString(event.Delta.raw)
		if !textPlain {
			var textErr error
			textStr, textErr = readString(event.Delta)
			if textErr != nil {
				return nil, false, nil
			}
		}
		if scope := options.wireValidation; scope != nil {
			respIDStr, _ := NativeUnwrapPlainString(event.ResponseID.raw)
			scope.mu.Lock()
			scope.receipt = NativeEventDeliveryReceipt{
				Span:            spanIdentity(options.observedNativeFrame.raw),
				ProtocolHash:    compiled.hash,
				Kind:            NativeReceiptOpenAIChatTextDelta,
				ResponseID:      respIDStr,
				EntityNamespace: cfg.EncodeNSChoiceContent,
				EntityKey:       "text",
				Text:            textStr,
				DeliveryChannel: cfg.EncodeDeliveryChannel,
				DeliveryKey:     "0",
				DeliveryPath:    "/choices/0/delta/content",
			}
			scope.mu.Unlock()
		}
		return []Value{options.observedNativeFrame}, true, nil
	}
	// Check encoder packageState already started, not failed, no global metadata
	key := executionStateKey{compiled: compiled, direction: EncodeEvent}
	prevState := options.State.packageStates[key]
	if prevState == nil || prevState.scope != options.Scope || len(prevState.slotRegions) != 0 || prevState.primitives == nil {
		return nil, false, nil
	}
	if cfg.EncodeSlotHasStarted >= len(prevState.slots) || prevState.slots[cfg.EncodeSlotHasStarted].raw != "true" {
		return nil, false, nil
	}
	if cfg.EncodeSlotHasFailed < len(prevState.slots) && prevState.slots[cfg.EncodeSlotHasFailed].raw == "true" {
		return nil, false, nil
	}
	if cfg.EncodeSlotHasGlobalM < len(prevState.slots) && prevState.slots[cfg.EncodeSlotHasGlobalM].raw == "true" {
		return nil, false, nil
	}
	// Resolve existing item identity without allocating new aliases
	itemIDStr, ok := NativeUnwrapPlainString(event.ItemID.raw)
	if !ok || itemIDStr == "" {
		return nil, false, nil
	}
	aliases := prevState.primitives.identities.aliases
	itemKey := aliases["item:"+itemIDStr]
	if itemKey == "" {
		return nil, false, nil
	}
	// If event also carries Index or CallID or ParentID, verify they already map to the same itemKey / valid parent!
	if event.Index != nil {
		if *event.Index < 0 {
			return nil, false, nil
		}
		ordAlias := "index:" + strconv.Itoa(*event.Index)
		if existing := aliases[ordAlias]; existing != itemKey {
			return nil, false, nil
		}
	}
	if !event.CallID.IsZero() {
		return nil, false, nil
	}
	if !event.ParentID.IsZero() {
		parentStr, ok := NativeUnwrapPlainString(event.ParentID.raw)
		if !ok || parentStr == "" || aliases["item:"+parentStr] == "" {
			return nil, false, nil
		}
	}
	// Verify targetItems[itemKey] exists, is kind:"text", and not finished
	if cfg.EncodeIdxTargetItems >= len(prevState.indexes) {
		return nil, false, nil
	}
	targetRec, exists := prevState.indexes[cfg.EncodeIdxTargetItems][itemKey]
	if !exists || !nativeHasStringField(targetRec.raw, "kind", "text") || nativeHasBoolField(targetRec.raw, "isFinished", true) {
		return nil, false, nil
	}
	// Extract text string from event.Delta
	textStr, textPlain := NativeUnwrapPlainString(event.Delta.raw)
	if !textPlain {
		var err error
		textStr, err = readString(event.Delta)
		if err != nil {
			return nil, false, nil
		}
	}
	// Resolve id, model, created from event / state / runtime
	idVal := event.ResponseID
	if idVal.IsZero() && cfg.EncodeSlotResponse < len(prevState.slots) {
		idVal = prevState.slots[cfg.EncodeSlotResponse]
	}
	if idVal.IsZero() && options.operation != nil {
		idVal = options.operation.id
	}
	if idVal.IsZero() {
		return nil, false, nil
	}
	modelVal := Value{}
	if cfg.EncodeSlotModel < len(prevState.slots) {
		modelVal = prevState.slots[cfg.EncodeSlotModel]
	}
	if modelVal.IsZero() && !options.clientModel.IsZero() {
		modelVal = options.clientModel
	}
	if modelVal.IsZero() && options.Scope.Model != "" {
		modelVal = StringValue(options.Scope.Model)
	}
	if modelVal.IsZero() {
		return nil, false, nil
	}
	var createdVal Value
	if cfg.EncodeSlotAttributes < len(prevState.slots) {
		if attrRaw := prevState.slots[cfg.EncodeSlotAttributes].raw; len(attrRaw) > 2 {
			if cv, ok := nativeExtractRawField(attrRaw, "created_at"); ok {
				createdVal = Value{raw: cv}
			}
		}
	}
	if createdVal.IsZero() && options.operation != nil {
		createdVal = options.operation.startedAt
	}
	if createdVal.IsZero() {
		return nil, false, nil
	}

	// Verify text tracker & position tracker already exist (initialized on first delta or ItemStarted)
	prims := prevState.primitives
	textTrackKey := streamTrackKey{channel: "body", item: itemKey}
	textTracker := prims.texts[textTrackKey]
	posTrackKey := streamTrackKey{channel: "content", item: itemKey}
	posTracker := prims.positions[posTrackKey]
	if textTracker == nil || posTracker == nil || len(posTracker.spans) == 0 {
		// Let VM initialize trackers on the very first delta!
		return nil, false, nil
	}
	// Verify semanticRanges already initialized for this itemIDStr (keyed by /itemId, e.g. "item:0")
	semRanges := prevState.semanticRanges
	var semText *deliveryStreamText
	if semRanges != nil {
		semText = semRanges.texts[deliveryRangeKey{channel: cfg.EncodeDeliveryChannel, text: itemIDStr}]
	}
	if len(compiled.mappings[EncodeEvent].semanticRanges) != 0 && semText == nil {
		return nil, false, nil
	}

	// Check UTF-16 length overflow
	u16Len := nativeUTF16Length(textStr)
	curPosEnd := prims.positionEnds["content"]
	if u16Len > math.MaxInt64-curPosEnd {
		return nil, false, nil
	}
	// Check coalescing condition for posTracker (always true on steady-state single text item)
	lastSpan := &posTracker.spans[len(posTracker.spans)-1]
	if lastSpan.output+lastSpan.length != curPosEnd {
		return nil, false, nil
	}

	// Format exact OpenAI Chat chunk JSON in sorted key order:
	// {"choices":[{"delta":{"content":...},"index":0}],"created":...,"id":...,"model":...,"object":"chat.completion.chunk"}
	// Wait: if textStr == "", openai-chat emits empty batch [] — fall back for empty delta!
	if textStr == "" {
		return nil, false, nil
	}
	var frameVal Value
	if !options.observedNativeFrame.IsZero() && options.observedNativeFrame.Len() <= limits.BufferBytes {
		// Same-protocol clean native replay: preserve exact upstream wire bytes with zero allocation!
		frameVal = options.observedNativeFrame
	} else {
		est := 112 + len(event.Delta.raw) + len(idVal.raw) + len(modelVal.raw) + len(createdVal.raw)
		if est > limits.BufferBytes {
			return nil, false, nil
		}
		buf := make([]byte, 0, est)
		buf = append(buf, `{"choices":[{"delta":{"content":`...)
		if textPlain && wireSpanStringUnchanged(textStr) {
			buf = append(buf, event.Delta.raw...)
		} else {
			buf = NativeAppendJSONString(buf, textStr)
		}
		buf = append(buf, `},"index":0}],"created":`...)
		buf = append(buf, createdVal.raw...)
		buf = append(buf, `,"id":`...)
		buf = append(buf, idVal.raw...)
		buf = append(buf, `,"model":`...)
		buf = append(buf, modelVal.raw...)
		buf = append(buf, `,"object":"chat.completion.chunk"}`...)
		if len(buf) > limits.BufferBytes {
			return nil, false, nil
		}
		frameVal = Value{raw: unsafe.String(unsafe.SliceData(buf), len(buf))}
	}

	if !event.ResponseID.IsZero() && cfg.EncodeSlotResponse < len(prevState.slots) && prevState.slots[cfg.EncodeSlotResponse].raw != event.ResponseID.raw {
		return nil, false, nil
	}

	// Advance trackers in-place (cannot fail now!)
	textTracker.Append(textStr)
	lastSpan.length += u16Len
	posTracker.length += u16Len
	prims.positionEnds["content"] = curPosEnd + u16Len
	if semText != nil {
		semText.source.Append(textStr)
		if semText.output != semText.source {
			semText.output.Append(textStr)
		}
		if len(semText.positions.spans) > 0 && !semText.positions.diverged {
			semText.positions.spans[len(semText.positions.spans)-1].length += u16Len
			semText.positions.source += u16Len
			semText.positions.output += u16Len
		} else {
			_ = semText.positions.append(textStr, textStr, func(s string) (int64, error) { return nativeUTF16Length(s), nil })
		}
	}
	prevState.hasRendered = true

	// Record NativeEventDeliveryReceipt on wireValidationScope so ConsumeTransformed skips re-parsing!
	if scope := options.wireValidation; scope != nil {
		respIDStr, _ := NativeUnwrapPlainString(idVal.raw)
		scope.mu.Lock()
		scope.receipt = NativeEventDeliveryReceipt{
			Span:            spanIdentity(frameVal.raw),
			ProtocolHash:    compiled.hash,
			Kind:            NativeReceiptOpenAIChatTextDelta,
			ResponseID:      respIDStr,
			EntityNamespace: cfg.EncodeNSChoiceContent,
			EntityKey:       "text",
			Text:            textStr,
			DeliveryChannel: cfg.EncodeDeliveryChannel,
			DeliveryKey:     "0",
			DeliveryPath:    "/choices/0/delta/content",
		}
		scope.mu.Unlock()
	}
	return []Value{frameVal}, true, nil
}

// NativeConsumeOpenAIChatReceipt advances WireStreamValidation.packageStream
// and deliveryRanges directly from a verified NativeEventDeliveryReceipt,
// skipping JSON re-parsing, specWireValidator, and deliveryRange extraction!
func NativeConsumeOpenAIChatReceipt(v *WireStreamValidation, receipt *NativeEventDeliveryReceipt, cfg NativeOpenAIChatStreamConfig) (bool, error) {
	ps := v.packageStream
	if ps == nil || v.deliveryAborted || ps.hasRejectedFrame || !ps.accepted.hasStarted || ps.accepted.isTerminal {
		return false, nil
	}
	if receipt.Kind != NativeReceiptOpenAIChatTextDelta {
		return false, nil
	}
	if ps.accepted.responseID != "" && receipt.ResponseID != "" && ps.accepted.responseID != receipt.ResponseID {
		return false, nil
	}
	if receipt.EntityNamespace >= len(ps.entities) {
		return false, nil
	}
	entity := ps.entities[receipt.EntityNamespace][receipt.EntityKey]
	if entity == nil || entity.definition != cfg.EncodeEntContent || entity.isFinished || entity.sealed {
		return false, nil
	}
	// Verify deliveryRanges is already initialized for channel 0, key "0"
	ranges := v.deliveryRanges
	if ranges == nil || len(ranges.pending) != 0 {
		return false, nil
	}
	dKey := deliveryRangeKey{channel: receipt.DeliveryChannel, text: receipt.DeliveryKey}
	prevText := ranges.texts[dKey]
	if prevText == nil || prevText.positions.diverged {
		return false, nil
	}
	u16Len := nativeUTF16Length(receipt.Text)
	if u16Len > math.MaxInt64-prevText.positions.source || u16Len > math.MaxInt64-prevText.positions.output {
		return false, nil
	}
	// Advance packageStreamValidation + deliveryRanges atomically!
	ps.frameNumber++
	ps.frameClass = wireFrameOrdinary
	entity.text.Append(receipt.Text)
	ps.hasPendingDelivery = true
	ps.frameHadResponse = ps.accepted.hasStarted
	ps.frameResponseID = ps.accepted.responseID
	ps.frameHasSequence = false
	ps.frameSequence = ps.accepted.sequence

	// Stage delivery range update cleanly (matching deliveryRangeStream.edit + observe for unchanged text)
	pending := ranges.edit(dKey)
	if len(pending.positions.next.spans) > 0 {
		pending.positions.next.spans[len(pending.positions.next.spans)-1].length += u16Len
	}
	pending.positions.next.source += u16Len
	pending.positions.next.output += u16Len
	if receipt.Text != "" {
		pending.source.deltas = append(pending.source.deltas, receipt.Text)
		pending.output.deltas = append(pending.output.deltas, receipt.Text)
		ranges.stagedBytes += len(receipt.Text)
	}

	ps.rangeItems, ps.rangeBytes = ranges.items, ranges.bytes+ranges.stagedBytes
	if err := ps.checkRetainedItems(0, "/delivery"); err != nil {
		return true, err
	}
	if err := ps.checkRetainedBytes(ps.identityBytes, "/delivery"); err != nil {
		return true, err
	}
	if err := ps.commitRetention(); err != nil {
		return true, err
	}
	return true, nil
}

// ============================================================================
// Anthropic — Native Stream Text Delta Encoder & Receipt (relay steady state)
// ============================================================================

// anthropicBodyChannel and anthropicTextDeltaPath name the mapping's own
// trackers: the item body that track_text maintains, and the payload location
// that validation records on the content block.
const (
	anthropicBodyChannel        = "body"
	anthropicArgumentsChannel   = "arguments"
	anthropicTextDeltaPath      = "/delta/text"
	anthropicThinkingDeltaPath  = "/delta/thinking"
	anthropicToolInputDeltaPath = "/delta/partial_json"
)

// nativeSlotUnset reports a state slot that still holds no value: absent, an
// empty string, false or null all mean the slot's update has not run.
func nativeSlotUnset(raw string) bool {
	return raw == "" || raw == `""` || raw == "false" || raw == "null"
}

// nativeScanAnthropicDeltaWire validates that raw is exactly an Anthropic
// content_block_delta frame for text_delta, thinking_delta or input_json_delta
// — no other keys, a two-key delta and a non-negative index — and returns the
// wire index, receipt kind and delivery path. The encode hook uses it on a
// proven-equivalent native replay frame.
func nativeScanAnthropicDeltaWire(raw string) (indexRaw string, kind NativeReceiptKind, deliveryPath string, ok bool) {
	var (
		hasType, hasIndex, hasDelta bool
		fieldCount                  int
	)
	endPos, scanOK := nativeScanObjectFields(raw, 0, func(k string, vs, ve int) bool {
		fieldCount++
		vr := raw[vs:ve]
		switch k {
		case "type":
			if hasType || vr != `"content_block_delta"` {
				return false
			}
			hasType = true
		case "index":
			if hasIndex {
				return false
			}
			n, nOK := NativeParseInt64(vr)
			if !nOK || n < 0 {
				return false
			}
			indexRaw = vr
			hasIndex = true
		case "delta":
			if hasDelta || raw[vs] != '{' {
				return false
			}
			var deltaTypeRaw, payloadKey string
			var dFields int
			dEnd, dOk := nativeScanObjectFields(raw, vs, func(dk string, dvs, dve int) bool {
				dFields++
				dv := raw[dvs:dve]
				switch dk {
				case "type":
					if deltaTypeRaw != "" {
						return false
					}
					deltaTypeRaw = dv
				case "text", "thinking", "partial_json":
					if payloadKey != "" || raw[dvs] != '"' {
						return false
					}
					se, _, sOK := NativeScanStringStrict(raw, dvs)
					if !sOK || se != dve {
						return false
					}
					payloadKey = dk
				default:
					return false
				}
				return true
			})
			if !dOk || dEnd != ve || dFields != 2 {
				return false
			}
			switch {
			case deltaTypeRaw == `"text_delta"` && payloadKey == "text":
				kind = NativeReceiptAnthropicTextDelta
				deliveryPath = anthropicTextDeltaPath
			case deltaTypeRaw == `"thinking_delta"` && payloadKey == "thinking":
				kind = NativeReceiptAnthropicThinkingDelta
				deliveryPath = anthropicThinkingDeltaPath
			case deltaTypeRaw == `"input_json_delta"` && payloadKey == "partial_json":
				kind = NativeReceiptAnthropicToolInputDelta
				deliveryPath = anthropicToolInputDeltaPath
			default:
				return false
			}
			hasDelta = true
		default:
			return false
		}
		return true
	})
	if !scanOK || !hasType || !hasIndex || !hasDelta || fieldCount != 3 || skipJSONSpace(raw, endPos) != len(raw) {
		return "", NativeReceiptNone, "", false
	}
	return indexRaw, kind, deliveryPath, true
}

// NativeEncodeAnthropicStreamEvent writes a steady-state text, thinking or
// tool-input delta straight to an Anthropic content_block_delta frame. Once
// the mapping has opened the message and the block, such a delta only advances
// the item's body tracker; every other event is left to the mapping.
func NativeEncodeAnthropicStreamEvent(ctx context.Context, compiled *Compiled, event *Event, options EvaluationContext, cfg NativeAnthropicStreamConfig) ([]Value, bool, error) {
	if !NativeCanFastPath(ctx, options) || event == nil || options.State == nil {
		return nil, false, nil
	}
	if event.Type != ItemDelta || event.SchemaVersion != ProtocolCoreVersion ||
		event.Native != nil || event.Item != nil || event.Response != nil || event.Request != nil ||
		event.Usage != nil || event.Media != nil || !event.Error.IsZero() || event.Unmapped != nil ||
		len(event.Metadata) != 0 || event.Collection != "" || event.rangeOrigin != nil ||
		event.omittedAuxiliary != nil || event.omittedControl != nil || event.auxiliary != nil || event.controlReceipt != nil ||
		event.Control != nil || event.prelude != nil ||
		!event.Delta.IsStringValue() || event.ItemID.IsZero() {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	limits := compiled.wireLimits(ctx, EncodeEvent)
	if len(event.Delta.raw) > limits.BufferBytes || len(compiled.mappings[EncodeEvent].deliveryRanges) != 0 ||
		len(compiled.mappings[EncodeEvent].semanticRanges) != 0 {
		return nil, false, nil
	}
	if !options.observedNativeFrame.IsZero() && options.observedNativeFrame.Len() <= limits.BufferBytes {
		// Same-protocol clean replay: the conversion already proved this event
		// is the frame's exact meaning, so the emission must be the frame
		// itself and the encoder state — which pure replay never initializes —
		// has nothing to add. The scan pins the receipt's entity to the wire
		// index; every other shape is left to the mapping, whose verbatim
		// replay emits the same bytes without a receipt.
		// The trackers keep digests, not text, so plain deltas borrow the frame.
		if !event.CallID.IsZero() {
			return nil, false, nil
		}
		textStr, textPlain := NativeUnwrapPlainString(event.Delta.raw)
		if !textPlain {
			var textErr error
			textStr, textErr = readString(event.Delta)
			if textErr != nil {
				return nil, false, nil
			}
		}
		indexRaw, receiptKind, deliveryPath, scanOK := nativeScanAnthropicDeltaWire(options.observedNativeFrame.raw)
		if !scanOK {
			return nil, false, nil
		}
		if scope := options.wireValidation; scope != nil {
			respIDStr, _ := NativeUnwrapPlainString(event.ResponseID.raw)
			scope.mu.Lock()
			scope.receipt = NativeEventDeliveryReceipt{
				Span:            spanIdentity(options.observedNativeFrame.raw),
				ProtocolHash:    compiled.hash,
				Kind:            receiptKind,
				ResponseID:      respIDStr,
				EntityNamespace: cfg.EncodeNSContentBlk,
				EntityKey:       indexRaw,
				Text:            textStr,
				DeliveryPath:    deliveryPath,
			}
			scope.mu.Unlock()
		}
		return []Value{options.observedNativeFrame}, true, nil
	}
	key := executionStateKey{compiled: compiled, direction: EncodeEvent}
	prevState := options.State.packageStates[key]
	if prevState == nil || prevState.scope != options.Scope || len(prevState.slotRegions) != 0 || prevState.hasTerminal ||
		prevState.primitives == nil || prevState.primitives.identities == nil {
		return nil, false, nil
	}
	slots := prevState.slots
	if cfg.EncodeSlotHasFailed >= len(slots) || cfg.EncodeSlotTerminal >= len(slots) ||
		cfg.EncodeSlotMessageContainer >= len(slots) || cfg.EncodeSlotResponse >= len(slots) || cfg.EncodeIdxItems >= len(prevState.indexes) {
		return nil, false, nil
	}
	if slots[cfg.EncodeSlotHasFailed].raw == "true" || !nativeSlotUnset(slots[cfg.EncodeSlotTerminal].raw) {
		return nil, false, nil
	}
	if !event.ResponseID.IsZero() && slots[cfg.EncodeSlotResponse].raw != event.ResponseID.raw {
		return nil, false, nil
	}
	container := slots[cfg.EncodeSlotMessageContainer].raw
	if !nativeHasBoolField(container, "isFinished", false) {
		return nil, false, nil
	}
	itemIDStr, ok := NativeUnwrapPlainString(event.ItemID.raw)
	if !ok || itemIDStr == "" {
		return nil, false, nil
	}
	aliases := prevState.primitives.identities.aliases
	itemKey := aliases["item:"+itemIDStr]
	if itemKey == "" {
		return nil, false, nil
	}
	if event.Index != nil {
		if *event.Index < 0 {
			return nil, false, nil
		}
		if bound := aliases["index:"+strconv.Itoa(*event.Index)]; bound != "" && bound != itemKey {
			return nil, false, nil
		}
	}
	if !event.ParentID.IsZero() {
		parent, plain := NativeUnwrapPlainString(event.ParentID.raw)
		if !plain || !nativeHasStringField(container, "id", parent) {
			return nil, false, nil
		}
	}
	record, exists := prevState.indexes[cfg.EncodeIdxItems][itemKey]
	if !exists || !nativeHasBoolField(record.raw, "hasStarted", true) || !nativeHasBoolField(record.raw, "isFinished", false) {
		return nil, false, nil
	}
	var (
		prefix       string
		middle       string
		receiptKind  NativeReceiptKind
		deliveryPath string
	)
	switch {
	case nativeHasStringField(record.raw, "kind", "text"):
		if !event.CallID.IsZero() {
			return nil, false, nil
		}
		prefix = `{"delta":{"text":`
		middle = `,"type":"text_delta"},"index":`
		receiptKind = NativeReceiptAnthropicTextDelta
		deliveryPath = anthropicTextDeltaPath
	case nativeHasStringField(record.raw, "kind", "reasoning"):
		if !event.CallID.IsZero() || cfg.EncodeEntThinkingBlock < 0 {
			return nil, false, nil
		}
		prefix = `{"delta":{"thinking":`
		middle = `,"type":"thinking_delta"},"index":`
		receiptKind = NativeReceiptAnthropicThinkingDelta
		deliveryPath = anthropicThinkingDeltaPath
	case nativeHasStringField(record.raw, "kind", "tool_call"):
		if cfg.EncodeEntToolUseBlock < 0 {
			return nil, false, nil
		}
		callIDRaw, hasCallID := nativeExtractRawField(record.raw, "callId")
		if _, hasName := nativeExtractRawField(record.raw, "name"); !hasName || !hasCallID {
			return nil, false, nil
		}
		if !event.CallID.IsZero() {
			if event.CallID.raw != callIDRaw {
				return nil, false, nil
			}
			callIDStr, plain := NativeUnwrapPlainString(event.CallID.raw)
			if !plain || callIDStr == "" {
				return nil, false, nil
			}
			if bound := aliases["call:"+callIDStr]; bound != "" && bound != itemKey {
				return nil, false, nil
			}
		}
		prefix = `{"delta":{"partial_json":`
		middle = `,"type":"input_json_delta"},"index":`
		receiptKind = NativeReceiptAnthropicToolInputDelta
		deliveryPath = anthropicToolInputDeltaPath
	default:
		return nil, false, nil
	}
	indexRaw, ok := nativeExtractRawField(record.raw, "index")
	if !ok {
		return nil, false, nil
	}
	if index, ok := NativeParseInt64(indexRaw); !ok || index < 0 {
		return nil, false, nil
	}
	var (
		tracker     *TextTracker
		toolTracker *streamTrackedTool
	)
	if receiptKind == NativeReceiptAnthropicToolInputDelta {
		toolTracker = prevState.primitives.tools[streamTrackKey{channel: anthropicArgumentsChannel, item: itemKey}]
		if toolTracker == nil || toolTracker.kind != JSONInput || toolTracker.isDone || toolTracker.isPlaceholder ||
			toolTracker.bufferStart != 0 || toolTracker.emitted != toolTracker.text.Length() {
			// Let the mapping open the tool block, replace its placeholder or finish it.
			return nil, false, nil
		}
	} else {
		tracker = prevState.primitives.texts[streamTrackKey{channel: anthropicBodyChannel, item: itemKey}]
		if tracker == nil {
			// Let the mapping open the block and create the tracker.
			return nil, false, nil
		}
	}
	textStr, textPlain := NativeUnwrapPlainString(event.Delta.raw)
	if !textPlain {
		var err error
		textStr, err = readString(event.Delta)
		if err != nil {
			return nil, false, nil
		}
	}
	if textStr == "" {
		return nil, false, nil
	}
	if toolTracker != nil {
		if options.State.packageStateBytes+len(textStr) > compiled.limits.BufferBytes {
			return nil, false, nil
		}
		if options.State.retention.budget != nil {
			if err := options.State.retention.check(options.State.packageStateItems, options.State.packageStateBytes+len(textStr)); err != nil {
				return nil, false, nil
			}
		}
	}
	var frameVal Value
	if !options.observedNativeFrame.IsZero() && options.observedNativeFrame.Len() <= limits.BufferBytes {
		// Same-protocol clean native replay: preserve exact upstream wire bytes.
		frameVal = options.observedNativeFrame
	} else {
		est := len(prefix) + len(event.Delta.raw) + len(middle) + len(indexRaw) + 32
		if est > limits.BufferBytes {
			return nil, false, nil
		}
		buf := make([]byte, 0, est)
		buf = append(buf, prefix...)
		if textPlain && wireSpanStringUnchanged(textStr) {
			buf = append(buf, event.Delta.raw...)
		} else {
			buf = NativeAppendJSONString(buf, textStr)
		}
		buf = append(buf, middle...)
		buf = append(buf, indexRaw...)
		buf = append(buf, `,"type":"content_block_delta"}`...)
		if len(buf) > limits.BufferBytes {
			return nil, false, nil
		}
		frameVal = Value{raw: unsafe.String(unsafe.SliceData(buf), len(buf))}
	}

	// Advance the only tracker this event moves; nothing can fail after here.
	if toolTracker != nil {
		toolTracker.input.WriteString(textStr)
		toolTracker.text.Append(textStr)
		toolTracker.emitted += len(textStr)
		prevState.primitives.toolBuffered += len(textStr)
		prevState.bytes += len(textStr)
		options.State.packageStateBytes += len(textStr)
		if options.State.retention.budget != nil {
			options.State.retention.commit(options.State.packageStateItems, options.State.packageStateBytes)
		}
	} else {
		tracker.Append(textStr)
	}
	prevState.hasRendered = true

	// Record NativeEventDeliveryReceipt so ConsumeTransformed skips re-parsing.
	if scope := options.wireValidation; scope != nil {
		respIDStr, _ := NativeUnwrapPlainString(slots[cfg.EncodeSlotResponse].raw)
		scope.mu.Lock()
		scope.receipt = NativeEventDeliveryReceipt{
			Span:            spanIdentity(frameVal.raw),
			ProtocolHash:    compiled.hash,
			Kind:            receiptKind,
			ResponseID:      respIDStr,
			EntityNamespace: cfg.EncodeNSContentBlk,
			EntityKey:       indexRaw,
			Text:            textStr,
			DeliveryPath:    deliveryPath,
		}
		scope.mu.Unlock()
	}
	return []Value{frameVal}, true, nil
}

// NativeConsumeAnthropicReceipt advances WireStreamValidation.packageStream
// from a verified NativeEventDeliveryReceipt, skipping JSON re-parsing and
// spec validation for a frame this codec has just written. It mirrors what
// the mapping's validator does to a text, thinking or tool-input delta on an
// open block.
func NativeConsumeAnthropicReceipt(v *WireStreamValidation, receipt *NativeEventDeliveryReceipt, cfg NativeAnthropicStreamConfig) (bool, error) {
	ps := v.packageStream
	if ps == nil || v.deliveryAborted || ps.hasRejectedFrame || !ps.accepted.hasStarted || ps.accepted.isTerminal {
		return false, nil
	}
	wantEnt := -1
	deltaPath := ""
	switch receipt.Kind {
	case NativeReceiptAnthropicTextDelta:
		wantEnt = cfg.EncodeEntTextBlock
		deltaPath = anthropicTextDeltaPath
	case NativeReceiptAnthropicThinkingDelta:
		wantEnt = cfg.EncodeEntThinkingBlock
		deltaPath = anthropicThinkingDeltaPath
	case NativeReceiptAnthropicToolInputDelta:
		wantEnt = cfg.EncodeEntToolUseBlock
		deltaPath = anthropicToolInputDeltaPath
	default:
		return false, nil
	}
	if wantEnt < 0 {
		return false, nil
	}
	if ps.accepted.responseID != "" && receipt.ResponseID != "" && ps.accepted.responseID != receipt.ResponseID {
		return false, nil
	}
	if receipt.EntityNamespace >= len(ps.entities) {
		return false, nil
	}
	entity := ps.entities[receipt.EntityNamespace][receipt.EntityKey]
	if entity == nil || entity.definition != wantEnt || entity.isFinished || entity.sealed {
		return false, nil
	}
	prior := ps.accepted
	// Advance packageStreamValidation exactly as a consumed content_block_delta
	// does: the delta is a generated observation, and it moves the block's
	// recorded payload location to its own delta field.
	pathBytes := len(deltaPath) - len(entity.payloadPath)
	if receipt.Kind == NativeReceiptAnthropicToolInputDelta {
		replacesPlaceholder := entity.isPlaceholder && receipt.Text != ""
		addedBytes := len(receipt.Text)
		if replacesPlaceholder {
			addedBytes -= entity.json.Len()
		}
		if err := ps.checkRetainedState(ps.identityBytes+pathBytes, ps.snapshotBytes+addedBytes, deltaPath); err != nil {
			return true, err
		}
		if replacesPlaceholder {
			ps.bufferedBytes -= entity.json.Len()
			entity.json.Reset()
			entity.isPlaceholder = false
		}
		entity.json.WriteString(receipt.Text)
		ps.bufferedBytes += len(receipt.Text)
	} else {
		if err := ps.checkRetainedBytes(ps.identityBytes+pathBytes, deltaPath); err != nil {
			return true, err
		}
		entity.text.Append(receipt.Text)
	}
	ps.frameNumber++
	ps.frameClass = wireFrameGenerated
	entity.payloadPath = deltaPath
	ps.identityBytes += pathBytes
	ps.frameHadResponse, ps.frameResponseID = prior.hasStarted, prior.responseID
	ps.frameHasSequence, ps.frameSequence = false, prior.sequence
	if err := ps.commitRetention(); err != nil {
		return true, v.rejectPackageFrame(ps.issue("/state", "stream owners exceed their shared budget", err))
	}
	ps.hasPendingDelivery = true
	return true, nil
}

// ============================================================================
// OpenAI Chat — Native Stream Delta Decoder (for stream256 same-protocol!)
// ============================================================================

// NativeDecodeOpenAIChatStreamFrame decodes steady-state OpenAI Chat SSE chunks
// (`{"choices":[{"delta":{"content":"..."},"index":0}],"created":...,"id":...,"model":...,"object":"chat.completion.chunk"}`)
// in a single pass.
func NativeDecodeOpenAIChatStreamFrame(ctx context.Context, v *WireStreamValidation, frame Value, options EvaluationContext, cfg NativeOpenAIChatStreamConfig) (*EventFrame, bool, error) {
	if !NativeCanFastPath(ctx, options) || v.packageStream == nil || v.deliveryAborted || v.packageStream.hasRejectedFrame {
		return nil, false, nil
	}
	if options.Scope != v.options.Scope || options.State == nil {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	ps := v.packageStream
	if !ps.accepted.hasStarted || ps.accepted.isTerminal {
		return nil, false, nil
	}
	raw := frame.raw
	limits := v.compiled.wireLimits(ctx, DecodeEvent)
	if len(raw) == 0 || len(raw) > limits.BufferBytes {
		return nil, false, nil
	}
	var (
		idVal, modelVal, createdVal         Value
		modelSpan                           [2]int
		textRaw                             string
		textPlain                           bool
		hasID, hasModel, hasObj, hasChoices bool
		hasCreated                          bool
	)
	endPos, ok := nativeScanObjectFields(raw, 0, func(k string, vs, ve int) bool {
		vr := raw[vs:ve]
		switch k {
		case "id":
			if hasID {
				return false
			}
			if _, ok := NativeUnwrapPlainString(vr); !ok {
				return false
			}
			idVal = Value{raw: vr}
			hasID = true
		case "model":
			if hasModel {
				return false
			}
			if _, ok := NativeUnwrapPlainString(vr); !ok {
				return false
			}
			modelVal = Value{raw: vr}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case "object":
			if hasObj || vr != `"chat.completion.chunk"` {
				return false
			}
			hasObj = true
		case "created":
			if hasCreated {
				return false
			}
			if _, ok := NativeParseInt64(vr); !ok {
				return false
			}
			createdVal = Value{raw: vr}
			hasCreated = true
		case "choices":
			if hasChoices || raw[vs] != '[' {
				return false
			}
			ci := skipJSONSpace(raw, vs+1)
			if ci >= ve || raw[ci] != '{' {
				return false
			}
			var hasIdx, hasFR, hasDelta bool
			cEnd, cOk := nativeScanObjectFields(raw, ci, func(ck string, cvs, cve int) bool {
				cv := raw[cvs:cve]
				switch ck {
				case "index":
					if hasIdx || cv != "0" {
						return false
					}
					hasIdx = true
				case "finish_reason":
					if hasFR || cv != "null" {
						return false
					}
					hasFR = true
				case "delta":
					if hasDelta || raw[cvs] != '{' {
						return false
					}
					var hasContent bool
					var dFields int
					dEnd, dOk := nativeScanObjectFields(raw, cvs, func(dk string, dvs, dve int) bool {
						dFields++
						dv := raw[dvs:dve]
						if dk != "content" || hasContent || raw[dvs] != '"' {
							return false
						}
						se, plain, ok := NativeScanStringStrict(raw, dvs)
						if !ok || se != dve {
							return false
						}
						textRaw = dv
						textPlain = plain
						hasContent = true
						return true
					})
					if !dOk || dEnd != cve || !hasContent || dFields != 1 {
						return false
					}
					hasDelta = true
				default:
					return false
				}
				return true
			})
			if !cOk || !hasIdx || !hasDelta {
				return false
			}
			ci = skipJSONSpace(raw, cEnd)
			if ci >= ve || raw[ci] != ']' || ci+1 != ve {
				return false
			}
			hasChoices = true
		default:
			return false
		}
		return true
	})
	if !ok || !hasID || !hasObj || !hasChoices || skipJSONSpace(raw, endPos) != len(raw) {
		return nil, false, nil
	}
	idStr, _ := NativeUnwrapPlainString(idVal.raw)
	if ps.accepted.responseID != "" && idStr != ps.accepted.responseID {
		return nil, false, nil
	}
	if cfg.DecodeNSChoiceContent >= len(ps.entities) {
		return nil, false, nil
	}
	entity := ps.entities[cfg.DecodeNSChoiceContent]["text"]
	if entity == nil || entity.definition != cfg.DecodeEntContent || entity.isFinished || entity.sealed {
		return nil, false, nil
	}
	key := executionStateKey{compiled: v.compiled, direction: DecodeEvent}
	prevState := options.State.packageStates[key]
	if prevState == nil || prevState.scope != options.Scope || len(prevState.slotRegions) != 0 {
		return nil, false, nil
	}
	// Verify state slots already match (started=true, response=idVal, model=modelVal, created=createdVal)
	if cfg.DecodeSlotStarted >= len(prevState.slots) || prevState.slots[cfg.DecodeSlotStarted].raw != "true" {
		return nil, false, nil
	}
	if cfg.DecodeSlotResponse >= len(prevState.slots) || prevState.slots[cfg.DecodeSlotResponse].raw != idVal.raw {
		return nil, false, nil
	}
	if hasModel && cfg.DecodeSlotModel < len(prevState.slots) && prevState.slots[cfg.DecodeSlotModel].raw != modelVal.raw {
		return nil, false, nil
	}
	if hasCreated && cfg.DecodeSlotCreated < len(prevState.slots) && prevState.slots[cfg.DecodeSlotCreated].raw != createdVal.raw {
		return nil, false, nil
	}
	// Verify items index already contains "text" (already started text item!)
	if cfg.DecodeIdxItems >= len(prevState.indexes) {
		return nil, false, nil
	}
	itemRec, exists := prevState.indexes[cfg.DecodeIdxItems]["text"]
	if !exists || itemRec.IsZero() {
		return nil, false, nil
	}
	pos, posOK := nativeExtractIntField(itemRec.raw, "position")
	if !posOK {
		pos, posOK = nativeExtractIntField(itemRec.raw, "index")
	}
	if !posOK || pos < 0 {
		return nil, false, nil
	}
	var textStr string
	if textPlain {
		textStr = textRaw[1 : len(textRaw)-1]
	} else {
		var err error
		textStr, err = readString(Value{raw: textRaw})
		if err != nil {
			return nil, false, nil
		}
	}
	if textStr == "" {
		return nil, false, nil
	}

	ps.frameNumber++
	ps.frameClass = wireFrameOrdinary
	ps.hasPendingDelivery = false
	entity.text.Append(textStr)
	ps.frameHadResponse = ps.accepted.hasStarted
	ps.frameResponseID = ps.accepted.responseID
	ps.frameHasSequence = false
	ps.frameSequence = ps.accepted.sequence
	if err := ps.commitRetention(); err != nil {
		return nil, true, v.annotatePackageFailure(v.rejectPackageFrame(ps.issue("/state", "stream owners exceed their shared budget", err)))
	}

	posInt := int(pos)
	ev := Event{
		SchemaVersion: ProtocolCoreVersion,
		Source:        v.compiled.identity,
		Type:          ItemDelta,
		ResponseID:    idVal,
		ParentID:      Value{raw: `"choice:0"`},
		ItemID:        Value{raw: `"text"`},
		Index:         &posInt,
		Delta:         Value{raw: textRaw},
		nativeDecoded: true,
	}
	ef := &EventFrame{
		Events:      []Event{ev},
		encoderHash: v.compiled.mappings[EncodeEvent].definitionHash,
		decoderHash: v.compiled.mappings[DecodeEvent].definitionHash,
	}
	if v.compiled.native.Preserve && !options.skipNativeFrame {
		ef.native = &Native{
			Source: Provenance{Protocol: v.compiled.identity, Direction: DecodeEvent, Scope: options.Scope},
			Value:  frame,
		}
		ef.nativeCleanDelta = true
		ef.nativeOrigEvent = ev
		ef.modelSpan = modelSpan
	}
	return ef, true, nil
}

// ============================================================================
// Tiny zero-alloc field lookup helpers for state index JSON records
// ============================================================================

func nativeExtractRawField(objRaw, wantKey string) (string, bool) {
	return wire.ExtractRawField(objRaw, wantKey)
}

func nativeExtractIntField(objRaw, wantKey string) (int64, bool) {
	return wire.ExtractIntField(objRaw, wantKey)
}

func nativeHasStringField(objRaw, wantKey, wantVal string) bool {
	return wire.HasStringField(objRaw, wantKey, wantVal)
}

func nativeHasBoolField(objRaw, wantKey string, want bool) bool {
	return wire.HasBoolField(objRaw, wantKey, want)
}

// --- native_reconcile.go ---

type nativeWireRangePlan struct {
	keys []string
}

func compileNativeWireRanges(plan *compiledOutputPlan) nativeWireRangePlan {
	if plan == nil || plan.expression.op != "object" || !plan.hasCanonicalFields {
		return nativeWireRangePlan{}
	}
	remaining := wireEmissionInstructionLimit
	var pure func(*compiledOutputPlan) bool
	pure = func(node *compiledOutputPlan) bool {
		if node == nil || remaining == 0 {
			return false
		}
		remaining--
		switch node.expression.op {
		case "read":
			from := node.expression.from
			return (from == "input" || from == "root") && len(node.expression.pointer) > 0
		case "literal":
			return true
		case "object":
			if !node.hasCanonicalFields {
				return false
			}
			for _, field := range node.collections.fields {
				if !pure(field.expression) {
					return false
				}
			}
		case "array":
			for _, child := range node.items {
				if !pure(child) {
					return false
				}
			}
		default:
			return false
		}
		return true
	}
	if !pure(plan) {
		return nativeWireRangePlan{}
	}
	keys := make([]string, len(plan.collections.fields))
	for index, field := range plan.collections.fields {
		keys[index] = field.key
	}
	return nativeWireRangePlan{keys: keys}
}

func (compiled *Compiled) reconcileMappedWire(ctx context.Context, direction Direction, source Provenance, original, before, after Value, limits Limits) (Value, error) {
	emission := compiled.mappings[direction].wireEmission
	if emission != nil && source.Protocol == compiled.identity && source.Path == "" && CanPreserveNative(source, compiled.Target(direction, source.Scope)) {
		if value, admitted, err := emission.native.reconcile(ctx, direction, original, before, after, limits); admitted {
			return value, err
		}
	}
	return reconcileNativeObserved(ctx, direction, original, before, after, compiled.native, limits)
}

func (plan nativeWireRangePlan) reconcile(ctx context.Context, direction Direction, original, before, after Value, limits Limits) (Value, bool, error) {
	if plan.keys == nil || limits.Depth < 1 || limits.Nodes < 1 || before.IsZero() || after.IsZero() {
		return Value{}, false, nil
	}
	trace, _ := ctx.Value(materializationTraceKey{}).(*MaterializationTrace)
	region := EngineRegion{Direction: direction, Stage: "native"}
	if spanIdentity(before.raw) == spanIdentity(after.raw) {
		if err := ctx.Err(); err != nil {
			return Value{}, true, err
		}
		if err := checkResourceValueObserved(original, limits, "wire", trace, region); err != nil {
			return Value{}, true, err
		}
		return original, true, nil
	}
	if !original.IsObject() || !before.IsObject() || !after.IsObject() || limits.Depth < 2 {
		return Value{}, false, nil
	}
	read := func(value Value) (Object, error) {
		reader := valueReader{isBorrowed: true, trace: trace, region: region}
		return value.readObjectWithin(&reader)
	}
	oldFields, oldErr := read(before)
	newFields, newErr := read(after)
	if oldErr != nil || newErr != nil || len(oldFields) != len(newFields) || limits.Nodes <= len(newFields) {
		return Value{}, false, nil
	}
	changed := false
	var knownFields int
	for _, key := range plan.keys {
		old, oldOK := oldFields[key]
		updated, newOK := newFields[key]
		if oldOK != newOK {
			return Value{}, false, nil
		}
		if !oldOK {
			continue
		}
		knownFields++
		if len(old.raw) == len(updated.raw) && strings.HasPrefix(old.raw, updated.raw) {
			continue
		}
		if old.IsArray() || old.IsObject() || updated.IsArray() || updated.IsObject() {
			return Value{}, false, nil
		}
		if equalNativeValues(old, updated) {
			continue
		}
		changed = true
		delete(oldFields, key)
	}
	if knownFields != len(newFields) {
		return Value{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return Value{}, true, err
	}
	if !changed {
		return Value{}, false, nil
	}
	fields, err := read(original)
	if err != nil || len(fields) == len(newFields) {
		return Value{}, false, nil
	}
	for _, key := range plan.keys {
		if _, unchanged := oldFields[key]; unchanged {
			continue
		}
		if value, present := newFields[key]; present {
			fields[key] = value
		}
	}
	outputFields := make([]jsonOutputField, 0, len(fields))
	for _, key := range sortedKeys(fields) {
		outputFields = append(outputFields, jsonOutputField{key: key, value: JSONLeaf(fields[key])})
	}
	output := JSONOutput{node: &jsonOutputNode{object: true, fields: outputFields}}
	parts := jsonOutputParts{trace: trace, region: region}
	if err := parts.prepare(ctx, output); err != nil {
		return Value{}, true, err
	}
	if parts.bytes > limits.BufferBytes {
		if err := ctx.Err(); err != nil {
			return Value{}, true, err
		}
		return Value{}, true, resourceFailure("wire", "bytes", limits.BufferBytes, parts.bytes)
	}
	value, err := parts.encode(ctx)
	if err == nil {
		err = checkResourceValueObserved(value, limits, "wire", trace, region)
	}
	if err != nil {
		return Value{}, true, err
	}
	return value, true, nil
}

// reconcileNative applies semantic differences to the received wire document.
// Fields absent from both rendered versions belong to the original wire node.
// Arrays need a declared identity when several changed nodes carry extensions;
// guessing their association would move extensions to the wrong tool/message.
func reconcileNative(ctx context.Context, original, before, after Value, policy NativePolicy, limits Limits) (Value, error) {
	return reconcileNativeObserved(ctx, "", original, before, after, policy, limits)
}

func reconcileNativeObserved(ctx context.Context, direction Direction, original, before, after Value, policy NativePolicy, limits Limits) (Value, error) {
	trace, _ := ctx.Value(materializationTraceKey{}).(*MaterializationTrace)
	region := EngineRegion{Direction: direction, Stage: "native"}
	state := nativeReconciler{ctx: ctx, policy: policy, limits: limits, deferred: max(original.Len(), before.Len(), after.Len()) >= 64<<10, trace: trace, region: region}
	output, err := state.merge(original, before, after, "", 1)
	if err != nil {
		return Value{}, err
	}
	var value Value
	if output.node != nil {
		parts := jsonOutputParts{trace: trace, region: region}
		if err := parts.prepare(ctx, output); err != nil {
			return Value{}, err
		}
		if parts.bytes > limits.BufferBytes {
			if err := ctx.Err(); err != nil {
				return Value{}, err
			}
			return Value{}, resourceFailure("wire", "bytes", limits.BufferBytes, parts.bytes)
		}
		if parts.matches(after.raw) {
			if err := ctx.Err(); err != nil {
				return Value{}, err
			}
			value = after
		} else {
			value, err = parts.encode(ctx)
		}
	} else {
		value, err = output.Encode(ctx)
	}
	if err != nil {
		return Value{}, err
	}
	if err := checkResourceValueObserved(value, limits, "wire", trace, region); err != nil {
		return Value{}, err
	}
	return value, nil
}

type nativeReconciler struct {
	ctx      context.Context
	policy   NativePolicy
	limits   Limits
	nodes    int
	deferred bool
	trace    *MaterializationTrace
	region   EngineRegion
}

func (state *nativeReconciler) merge(original, before, after Value, path string, depth int) (JSONOutput, error) {
	if err := state.ctx.Err(); err != nil {
		return JSONOutput{}, err
	}
	state.nodes++
	if depth > state.limits.Depth {
		return JSONOutput{}, &ResourceLimitError{Domain: "native_reconciliation", Metric: "depth", Limit: state.limits.Depth, Observed: depth, Path: path}
	}
	if state.nodes > state.limits.Nodes {
		return JSONOutput{}, &ResourceLimitError{Domain: "native_reconciliation", Metric: "nodes", Limit: state.limits.Nodes, Observed: state.nodes, Path: path}
	}
	if state.equal(before, after) {
		return JSONLeaf(original), nil
	}
	// A fully represented subtree has no unmapped native fields to associate.
	// Its semantic replacement is authoritative, including reorders and deletions.
	if state.equal(original, before) {
		return JSONLeaf(after), nil
	}
	if original.IsObject() && before.IsObject() && after.IsObject() {
		return state.mergeObject(original, before, after, path, depth)
	}
	if valueType(original) == ArrayType && valueType(before) == ArrayType && valueType(after) == ArrayType {
		return state.mergeArray(original, before, after, path, depth)
	}
	return JSONLeaf(after), nil
}

func (state *nativeReconciler) mergeObject(original, before, after Value, path string, depth int) (JSONOutput, error) {
	// Container types were checked at the boundary; Value is already valid JSON.
	fields, _ := original.readObjectWithin(state.reader(original))
	oldFields, _ := before.readObjectWithin(state.reader(before))
	newFields, _ := after.readObjectWithin(state.reader(after))
	for key := range oldFields {
		if _, exists := newFields[key]; !exists {
			delete(fields, key)
		}
	}
	var result map[string]JSONOutput
	if state.deferred {
		result = make(map[string]JSONOutput, max(len(fields), len(newFields)))
		for key, value := range fields {
			result[key] = JSONLeaf(value)
		}
	}
	for _, key := range sortedKeys(newFields) {
		oldValue, wasPresent := oldFields[key]
		newValue := newFields[key]
		if !wasPresent {
			if state.deferred {
				result[key] = JSONLeaf(newValue)
			} else {
				fields[key] = newValue
			}
			continue
		}
		merged, err := state.merge(fields[key], oldValue, newValue, path+"/"+escapePointer(key), depth+1)
		if err != nil {
			return JSONOutput{}, err
		}
		if !merged.IsZero() {
			if state.deferred {
				result[key] = merged
			} else {
				fields[key] = merged.value
			}
		}
	}
	if state.deferred {
		return JSONObject(result), nil
	}
	value, err := EncodeValue(fields)
	return JSONLeaf(value), err
}

func (state *nativeReconciler) mergeArray(original, before, after Value, path string, depth int) (JSONOutput, error) {
	items, _ := original.readArrayWithin(state.reader(original))
	oldItems, _ := before.readArrayWithin(state.reader(before))
	newItems, _ := after.readArrayWithin(state.reader(after))
	if len(newItems) == 0 {
		return JSONLeaf(after), nil
	}
	if len(items) != len(oldItems) {
		return JSONOutput{}, fmt.Errorf("%s: decoder/encoder changed native array cardinality; an explicit mapping is required", path)
	}
	indices, err := matchNativeItems(oldItems, newItems, state.policy.ArrayKeys[path])
	if err != nil {
		return JSONOutput{}, fmt.Errorf("%s: %w", path, err)
	}
	var result []JSONOutput
	var values []Value
	if state.deferred {
		result = make([]JSONOutput, len(newItems))
	} else {
		values = make([]Value, len(newItems))
	}
	for index, item := range newItems {
		previous := indices[index]
		if previous < 0 {
			if state.deferred {
				result[index] = JSONLeaf(item)
			} else {
				values[index] = item
			}
			continue
		}
		merged, err := state.merge(items[previous], oldItems[previous], item, fmt.Sprintf("%s/%d", path, index), depth+1)
		if err != nil {
			return JSONOutput{}, err
		}
		if state.deferred {
			result[index] = merged
		} else {
			values[index] = merged.value
		}
	}
	if state.deferred {
		return JSONArray(result), nil
	}
	value, err := EncodeValue(values)
	return JSONLeaf(value), err
}

func (state *nativeReconciler) reader(value Value) *valueReader {
	reader := requestValueReader(value)
	reader.trace, reader.region = state.trace, state.region
	return reader
}

func (state *nativeReconciler) equal(left, right Value) bool {
	if state.trace == nil {
		return equalNativeValues(left, right)
	}
	if len(left.raw) == len(right.raw) && strings.HasPrefix(left.raw, right.raw) {
		return true
	}
	if left.IsZero() || right.IsZero() {
		return false
	}
	leftReader, rightReader := state.reader(left), state.reader(right)
	leftReader.minimumSharedBytes, rightReader.minimumSharedBytes = 0, 0
	return equalNativeRoots(left, right, leftReader, rightReader)
}

func matchNativeItems(before, after []Value, key string) ([]int, error) {
	indices := make([]int, len(after))
	lookup := make(map[string][]int, len(before))
	for index, item := range before {
		identity, err := nativeItemIdentity(item, key)
		if err != nil {
			return nil, err
		}
		lookup[identity] = append(lookup[identity], index)
		if key != "" && len(lookup[identity]) > 1 {
			return nil, fmt.Errorf("duplicate native array identity")
		}
	}
	used := make(map[int]bool, len(after))
	seen := make(map[string]bool, len(after))
	var unmatched []int
	for index, item := range after {
		indices[index] = -1
		identity, err := nativeItemIdentity(item, key)
		if err != nil {
			return nil, err
		}
		if key != "" && seen[identity] {
			return nil, fmt.Errorf("duplicate updated array identity")
		}
		seen[identity] = true
		matches := lookup[identity]
		if len(matches) == 0 {
			unmatched = append(unmatched, index)
			continue
		}
		previous := matches[0]
		indices[index], used[previous] = previous, true
		if key == "" {
			lookup[identity] = matches[1:]
		}
	}
	if key != "" || len(unmatched) == 0 {
		return indices, nil
	}
	var remaining []int
	for index := range before {
		if !used[index] {
			remaining = append(remaining, index)
		}
	}
	if len(remaining) == 0 {
		return indices, nil
	}
	if len(remaining) == 1 && len(unmatched) == 1 {
		indices[unmatched[0]] = remaining[0]
		return indices, nil
	}
	return nil, fmt.Errorf("ambiguous native array edits; declare native.arrayKeys for stable item identities")
}

func nativeItemIdentity(item Value, key string) (string, error) {
	if key != "" {
		pointer, err := parsePointer(key)
		if err != nil {
			return "", err
		}
		item, err = readValuePointer(item, pointer)
		if err != nil {
			return "", err
		}
		if item.IsZero() || item.IsNull() || item.IsObject() || valueType(item) == ArrayType {
			return "", fmt.Errorf("native array identity must be a present scalar")
		}
	}
	var decoded any
	if err := item.Decode(&decoded); err != nil {
		return "", err
	}
	canonical, err := EncodeValue(decoded)
	if err != nil {
		return "", err
	}
	return string(canonical.Bytes()), nil
}

// Compare immutable subvalues without decoding unrelated large strings. Only
// the root may bypass numeric validation when its complete spelling is equal.
func equalNativeValues(left, right Value) bool {
	if left.raw == right.raw {
		return true
	}
	if left.IsZero() || right.IsZero() {
		return false
	}
	leftReader, rightReader := newNativeComparisonReader(left), newNativeComparisonReader(right)
	return equalNativeRoots(left, right, leftReader, rightReader)
}

func newNativeComparisonReader(root Value) *valueReader {
	// Comparison returns no views. Borrow even small fragments for its duration,
	// retaining the root index so nested containers do not rescan large payloads.
	reader := requestValueReader(root)
	reader.minimumSharedBytes = 0
	return reader
}

func equalNativeRoots(left, right Value, leftReader, rightReader *valueReader) bool {
	if left.IsObject() && right.IsObject() {
		before, _ := left.readObjectWithin(leftReader)
		after, _ := right.readObjectWithin(rightReader)
		if len(before) != len(after) {
			return false
		}
		// Preserve the original short-field precheck: a model change should not
		// traverse unrelated history first just because map order changes.
		for key, value := range before {
			other, exists := after[key]
			if !exists {
				return false
			}
			if len(value.raw) <= requestViewMinBytes && len(other.raw) <= requestViewMinBytes {
				leftReader.opaque(value.Len() + other.Len())
				if !equalValues(value, other) {
					return false
				}
			}
		}
		return equalNativeObjectFields(before, after, leftReader, rightReader)
	}
	return equalNativeValuesWithin(left, right, leftReader, rightReader)
}

func equalNativeValuesWithin(left, right Value, leftReader, rightReader *valueReader) bool {
	leftRaw, rightRaw := strings.TrimSpace(left.raw), strings.TrimSpace(right.raw)
	switch leftRaw[0] {
	case '{':
		if rightRaw[0] != '{' {
			return false
		}
		before, _ := left.readObjectWithin(leftReader)
		after, _ := right.readObjectWithin(rightReader)
		return equalNativeObjectFields(before, after, leftReader, rightReader)
	case '[':
		if rightRaw[0] != '[' {
			return false
		}
		before, _ := left.readArrayWithin(leftReader)
		after, _ := right.readArrayWithin(rightReader)
		if len(before) != len(after) {
			return false
		}
		for index, value := range before {
			if !equalNativeValuesWithin(value, after[index], leftReader, rightReader) {
				return false
			}
		}
		return true
	case '"':
		if rightRaw[0] != '"' {
			return false
		}
		if leftRaw == rightRaw {
			return true
		}
		var before, after string
		leftReader.opaque(left.Len() + right.Len())
		return left.Decode(&before) == nil && right.Decode(&after) == nil && before == after
	case 'n', 't', 'f':
		return leftRaw == rightRaw
	default:
		if rightRaw[0] != '-' && (rightRaw[0] < '0' || rightRaw[0] > '9') {
			return false
		}
		leftReader.opaque(len(leftRaw))
		before, ok := exactNumber(leftRaw)
		if !ok {
			return false
		}
		rightReader.opaque(len(rightRaw))
		after, ok := exactNumber(rightRaw)
		return ok && before.Cmp(after) == 0
	}
}

func equalNativeObjectFields(before, after Object, leftReader, rightReader *valueReader) bool {
	if len(before) != len(after) {
		return false
	}
	for key, value := range before {
		other, exists := after[key]
		if !exists || !equalNativeValuesWithin(value, other, leftReader, rightReader) {
			return false
		}
	}
	return true
}

// --- native_regions.go ---

const maxNativeRegions = 32

var nativeRegionReplayPool = sync.Pool{New: func() any { return new(nativeRegionReplay) }}

type nativeRegionDependencies struct {
	fields, bindings         uint64
	context, runtime, native bool
	unsupported              bool
	freeRecursion            bool
}

func (deps *nativeRegionDependencies) merge(other nativeRegionDependencies) {
	deps.fields |= other.fields
	deps.bindings |= other.bindings
	deps.context = deps.context || other.context
	deps.runtime = deps.runtime || other.runtime
	deps.native = deps.native || other.native
	deps.unsupported = deps.unsupported || other.unsupported
	deps.freeRecursion = deps.freeRecursion || other.freeRecursion
}

type nativeRegion struct {
	address uint32
	deps    nativeRegionDependencies
}

func compileNativeRegions(direction Direction, root *compiledOutputPlan, program *documentExpressionProgram) []nativeRegion {
	if direction != EncodeRequest && direction != EncodeResponse {
		return nil
	}
	core := reflect.TypeFor[Request]()
	if direction == EncodeResponse {
		core = reflect.TypeFor[Response]()
	}
	var allFields uint64
	keys := make(map[string]uint64, core.NumField())
	for _, field := range typedLimitPlans[core].fields {
		key, _, _ := strings.Cut(core.Field(field.index).Tag.Get("json"), ",")
		mask := uint64(1) << field.index
		keys[key] = mask
		allFields |= mask
	}
	var regions []nativeRegion
	var facts func(*compiledOutputPlan) nativeRegionDependencies
	recorded := make(map[*compiledOutputPlan]nativeRegionDependencies)
	facts = func(plan *compiledOutputPlan) nativeRegionDependencies {
		if plan == nil {
			return nativeRegionDependencies{}
		}
		if known, ok := recorded[plan]; ok {
			return known
		}
		expression := plan.expression
		deps := nativeRegionDependencies{unsupported: plan.hasStreamWrites || plan.hasOutputStreamRead || plan.hasEncodingStateRead || plan.hasCapture || plan.hasSourceCapture || plan.indexSlots != 0,
			native: plan.hasNativeTarget}
		switch expression.op {
		case "read":
			switch expression.from {
			case "root", "input":
				deps.fields = allFields
				if len(expression.pointer) != 0 && keys[expression.pointer[0]] != 0 {
					deps.fields = keys[expression.pointer[0]]
				}
			case "binding":
				if expression.storageSlot >= 64 {
					deps.unsupported = true
				}
				deps.bindings = uint64(1) << expression.storageSlot
			case "context":
				deps.context = true
			case "runtime":
				deps.runtime = true
			case "item":
			default:
				deps.unsupported = true
			}
		case "require_disposition", "resolve_item", "project_range", "read_delivered_item", "remember", "recall", "forget", "with_index", "index_size", "index_values":
			deps.unsupported = true
		case "recur":
			deps.freeRecursion = true
		}
		body := facts(plan.body)
		if expression.op == "let" {
			body.bindings &^= uint64(1) << expression.storageSlot
		}
		if expression.op == "walk" {
			body.freeRecursion = false
		}
		deps.merge(body)
		for _, child := range [...]*compiledOutputPlan{plan.source, plan.when, plan.then, plan.otherwise} {
			deps.merge(facts(child))
		}
		for _, child := range plan.items {
			deps.merge(facts(child))
		}
		fields, choices := plan.readCollections()
		for _, field := range fields {
			deps.merge(facts(field.expression))
		}
		for _, child := range choices {
			deps.merge(facts(child))
		}
		recorded[plan] = deps
		return deps
	}
	seen := make(map[*compiledOutputPlan]bool)
	var selectRegions func(*compiledOutputPlan, bool)
	selectRegions = func(plan *compiledOutputPlan, candidate bool) {
		if plan == nil || seen[plan] || len(regions) == maxNativeRegions {
			return
		}
		seen[plan] = true
		if candidate && plan.opcode != documentRead && plan.opcode != documentLiteral && plan.opcode != documentOmit {
			if deps := facts(plan); !deps.unsupported && !deps.freeRecursion && bits.OnesCount64(deps.bindings) <= 2 {
				regions = append(regions, nativeRegion{program.entries[plan], deps})
			}
		}
		fields, choices := plan.readCollections()
		switch plan.expression.op {
		case "object":
			for _, field := range fields {
				selectRegions(field.expression, true)
			}
		case "let":
			selectRegions(plan.source, true)
			selectRegions(plan.body, false)
		case "if", "choose":
			selectRegions(plan.then, false)
			selectRegions(plan.otherwise, false)
			for _, key := range sortedKeys(choices) {
				selectRegions(choices[key], false)
			}
		case "merge", "merge_deep":
			for _, child := range plan.items {
				selectRegions(child, true)
			}
		}
	}
	selectRegions(root, false)
	slices.SortFunc(regions, func(left, right nativeRegion) int { return int(left.address) - int(right.address) })
	return regions
}

type nativeRegionReceipt struct {
	result             plannedOutput
	bindings           [2]JSONOutput
	steps              int
	walk               int
	directStart        int
	directEnd          int
	directNodes        int
	directRelMaxDepth  int
	directForwardValid bool
	directForwardSteps uint
	directSchema       *wireSchemaPlan
	isDirect           bool
	status             uint8
}

type nativeRegionReplay struct {
	regions       []nativeRegion
	receipts      []nativeRegionReceipt
	currentReq    *Request
	baselineReq   *Request
	currentResp   *Response
	baselineResp  *Response
	known, dirty  uint64
	context       Value
	runtime       evaluationRuntime
	native        *nativeEvaluation
	workLimits    Limits
	outputLimits  Limits
	isBaseline    bool
	reused        int
	ownerValid    bool
	ownerLimits   Limits
	ownerVerdicts []ownerEffectVerdict
}

func (compiled *Compiled) newNativeRegionReplay(ctx context.Context, direction Direction, input any, native *Native, options EvaluationContext) *nativeRegionReplay {
	regions := compiled.mappings[direction].nativeRegions
	if len(regions) == 0 || options.disableNativeRegions || !compiled.native.Preserve || native == nil || native.Source.Path != "" ||
		!CanPreserveNative(native.Source, compiled.target(direction, options)) || !CheckScope(native.Source.Scope, options.Scope) ||
		options.State != nil || options.packageTransaction != nil || options.outputStream != nil || options.continuationInput != nil ||
		options.continuation != nil {
		return nil
	}
	replay := nativeRegionReplayPool.Get().(*nativeRegionReplay)
	receipts := replay.receipts
	if cap(receipts) < len(regions) {
		receipts = make([]nativeRegionReceipt, len(regions))
	} else {
		receipts = receipts[:len(regions)]
		clear(receipts)
	}
	*replay = nativeRegionReplay{regions: regions, receipts: receipts}
	switch doc := input.(type) {
	case *Request:
		replay.currentReq = doc
	case *Response:
		replay.currentResp = doc
	default:
		releaseNativeRegionReplay(replay)
		return nil
	}
	return replay
}

func releaseNativeRegionReplay(replay *nativeRegionReplay) {
	if replay == nil {
		return
	}
	receipts := replay.receipts
	clear(receipts)
	*replay = nativeRegionReplay{receipts: receipts[:0]}
	nativeRegionReplayPool.Put(replay)
}

func (replay *nativeRegionReplay) setBaseline(input any) {
	switch doc := input.(type) {
	case *Request:
		replay.baselineReq = doc
	case *Response:
		replay.baselineResp = doc
	}
}

func (replay *nativeRegionReplay) compareFields(mask uint64) bool {
	unknown := mask &^ replay.known
	if unknown != 0 {
		if replay.currentReq != nil && replay.baselineReq != nil {
			for _, field := range requestFieldComparators {
				if unknown&field.bit != 0 && !field.equal(replay.currentReq, replay.baselineReq) {
					replay.dirty |= field.bit
				}
			}
		} else if replay.currentResp != nil && replay.baselineResp != nil {
			for _, field := range responseFieldComparators {
				if unknown&field.bit != 0 && !field.equal(replay.currentResp, replay.baselineResp) {
					replay.dirty |= field.bit
				}
			}
		} else {
			replay.dirty |= unknown
		}
		replay.known |= unknown
	}
	return replay.dirty&mask == 0
}

func (replay *nativeRegionReplay) equivalentEnvironment(deps nativeRegionDependencies, state *evaluation) bool {
	if deps.context && replay.context != state.context || deps.runtime && replay.runtime != state.runtime {
		return false
	}
	if !deps.native {
		return true
	}
	left, right := replay.native, state.native
	return left != nil && right != nil && left.target.Protocol == right.target.Protocol && left.target.Direction == right.target.Direction &&
		left.target.Scope == right.target.Scope && left.limits == right.limits && left.continuation == right.continuation
}

func (replay *nativeRegionReplay) enter(address uint32, state *evaluation) (uint8, plannedOutput, bool) {
	index, ok := slices.BinarySearchFunc(replay.regions, address, func(region nativeRegion, address uint32) int {
		return int(region.address) - int(address)
	})
	if !ok {
		return 0, plannedOutput{}, false
	}
	receipt := &replay.receipts[index]
	deps := replay.regions[index].deps
	budget := state.budget
	if !replay.isBaseline {
		if receipt.status != 0 {
			receipt.status = 3
			return 0, plannedOutput{}, false
		}
		receipt.steps, receipt.walk, receipt.status = budget.steps, budget.walkNodes, 1
		for slot := 0; deps.bindings != 0; slot++ {
			binding := bits.TrailingZeros64(deps.bindings)
			receipt.bindings[slot] = state.bindings[binding]
			deps.bindings &= deps.bindings - 1
		}
		return uint8(index + 1), plannedOutput{}, false
	}
	if receipt.status != 2 || receipt.steps > budget.stepLimit-budget.steps || receipt.walk > budget.limits.Nodes-budget.walkNodes ||
		!replay.equivalentEnvironment(deps, state) || !replay.compareFields(deps.fields) || state.ctx.Err() != nil {
		return 0, plannedOutput{}, false
	}
	for slot := 0; deps.bindings != 0; slot++ {
		binding := bits.TrailingZeros64(deps.bindings)
		if receipt.bindings[slot] != state.bindings[binding] {
			return 0, plannedOutput{}, false
		}
		deps.bindings &= deps.bindings - 1
	}
	budget.steps += receipt.steps
	budget.walkNodes += receipt.walk
	state.checkCancellationOnNextStep()
	replay.reused++
	return 0, receipt.result, true
}

func (replay *nativeRegionReplay) leave(slot uint8, result plannedOutput, budget *evaluationBudget) {
	receipt := &replay.receipts[slot-1]
	if receipt.status == 1 {
		receipt.result = result
		receipt.steps = budget.steps - receipt.steps
		receipt.walk = budget.walkNodes - receipt.walk
		receipt.status = 2
	}
}

func (replay *nativeRegionReplay) leaveDirect(slot uint8, start, end, nodes, relMaxDepth int, forwardValid bool, forwardSteps uint, schema *wireSchemaPlan, ok bool, budget *evaluationBudget) {
	receipt := &replay.receipts[slot-1]
	if receipt.status == 1 {
		if !ok || start < 0 || end <= start {
			receipt.status = 3
			return
		}
		receipt.directStart = start
		receipt.directEnd = end
		receipt.directNodes = nodes
		receipt.directRelMaxDepth = relMaxDepth
		receipt.directForwardValid = forwardValid
		receipt.directForwardSteps = forwardSteps
		receipt.directSchema = schema
		receipt.isDirect = true
		receipt.steps = budget.steps - receipt.steps
		receipt.walk = budget.walkNodes - receipt.walk
		receipt.status = 2
	}
}

func (replay *nativeRegionReplay) materializeDirect(fullWire string) {
	if replay == nil || replay.isBaseline {
		return
	}
	for index := range replay.receipts {
		receipt := &replay.receipts[index]
		if !receipt.isDirect || receipt.status != 2 {
			continue
		}
		if receipt.directStart < 0 || receipt.directEnd > len(fullWire) || receipt.directStart >= receipt.directEnd {
			receipt.status = 3
			continue
		}
		raw := fullWire[receipt.directStart:receipt.directEnd]
		receipt.result = plannedOutput{output: JSONOutput{value: Value{raw: raw}}, bytes: len(raw)}
	}
}

func (replay *nativeRegionReplay) seedCache(cache *semanticCache) {
	if replay == nil || cache == nil {
		return
	}
	for index := range replay.receipts {
		receipt := &replay.receipts[index]
		if !receipt.isDirect || receipt.status != 2 {
			continue
		}
		raw := receipt.result.output.value
		if len(raw.raw) < semanticCacheMinBytes {
			continue
		}
		cache.store(raw, semanticValueEntry{
			metrics:              semanticMetrics{bytes: len(raw.raw), nodes: receipt.directNodes, depth: receipt.directRelMaxDepth},
			hasMetrics:           true,
			normalized:           raw,
			hasNormalized:        true,
			stable:               true,
			hasVerifiedForward:   receipt.directForwardValid,
			verifiedSchema:       receipt.directSchema,
			verifiedForwardSteps: receipt.directForwardSteps,
		})
	}
}

func (replay *nativeRegionReplay) recordOwnerEffects(verdicts []ownerEffectVerdict, limits Limits) {
	if replay == nil || replay.isBaseline || len(verdicts) == 0 {
		return
	}
	for index := range verdicts {
		if verdicts[index].failed {
			return
		}
	}
	replay.ownerVerdicts = verdicts
	replay.ownerLimits = limits
	replay.ownerValid = true
}

func (replay *nativeRegionReplay) reuseOwnerEffects(limits Limits) []ownerEffectVerdict {
	if replay == nil || !replay.isBaseline || !replay.ownerValid || replay.ownerLimits != limits {
		return nil
	}
	var mask uint64
	if replay.currentReq != nil {
		mask = requestContentBit
	} else if replay.currentResp != nil {
		mask = responseOwnerBits
	} else {
		return nil
	}
	if !replay.compareFields(mask) {
		return nil
	}
	return replay.ownerVerdicts
}

// --- native_wire_fields.go ---

const maxNativeWireFields = 128

type nativeWireField struct {
	key        string
	first, end int
}

func (parts *jsonOutputParts) rememberNativeField(key string, first int) {
	if parts.nativeFields == nil {
		return
	}
	if count := len(parts.nativeFields); count == maxNativeWireFields || count > 0 && parts.nativeFields[count-1].key >= key {
		parts.nativeFields = nil
		return
	}
	parts.nativeFields = append(parts.nativeFields, nativeWireField{key, first, parts.count})
}

func (parts *jsonOutputParts) readNativeField(field nativeWireField) Value {
	if field.end-field.first == 1 {
		return Value{raw: parts.readPart(field.first)}
	}
	var text strings.Builder
	bytes := 0
	for index := field.first; index < field.end; index++ {
		bytes += len(parts.readPart(index))
	}
	text.Grow(bytes)
	for index := field.first; index < field.end; index++ {
		text.WriteString(parts.readPart(index))
	}
	return Value{raw: text.String()}
}

func (parts *jsonOutputParts) matchesNativeField(field nativeWireField, raw string) bool {
	for index := field.first; index < field.end; index++ {
		part := parts.readPart(index)
		if !strings.HasPrefix(raw, part) {
			return false
		}
		raw = raw[len(part):]
	}
	return raw == ""
}

func (pending pendingWireEmission) canUseNativeRanges(mapping compiledMapping, contract compiledWireContract, limits Limits) bool {
	validator, ok := contract.contextValidator.(*specWireValidator)
	parts := pending.parts
	return ok && contract.packageStream == nil && mapping.output == nil && pending.joinErr == nil && pending.frameSequence == nil &&
		parts != nil && parts.nativeFields != nil && parts.bytes <= limits.BufferBytes && parts.meter != nil && parts.meterErr == nil &&
		parts.meter.limits == limits && parts.forward != nil && parts.forward.valid && parts.forward.schema == validator.schema
}

type wireAssertionProjection struct {
	keys []string
	full bool
}

func compileWireAssertionProjection(assertions []compiledWireAssertion) wireAssertionProjection {
	keys := make(map[string]bool)
	var read func([]compiledWireAssertion, bool) bool
	addReads := func(expression runtimeExpression, localRoot bool) bool {
		if !expression.isBound() {
			return true
		}
		program := expression.executable
		if expression.end == 0 {
			return false
		}
		for _, entry := range program.bytecode.Entries[expression.root:expression.end] {
			if program.operation(entry) != "read" {
				continue
			}
			if from := program.readSource(entry); from == "root" || from == "input" && localRoot {
				pointer := program.unpack(entry).pointer
				if len(pointer) == 0 {
					return false
				}
				keys[pointer[0]] = true
			}
		}
		return true
	}
	read = func(assertions []compiledWireAssertion, localRoot bool) bool {
		for _, assertion := range assertions {
			selectedRoot := localRoot && len(assertion.pointer) == 0
			if localRoot && len(assertion.pointer) != 0 {
				keys[assertion.pointer[0]] = true
			}
			if selectedRoot && (assertion.schema != nil || len(assertion.each) != 0) ||
				!addReads(assertion.when, localRoot) || !addReads(assertion.reasonProgram, localRoot) || !addReads(assertion.check, selectedRoot) ||
				!read(assertion.group, selectedRoot) || !read(assertion.each, false) {
				return false
			}
		}
		return true
	}
	if !read(assertions, true) {
		return wireAssertionProjection{full: true}
	}
	return wireAssertionProjection{keys: sortedKeys(keys)}
}

func (validator *specWireValidator) checkNativeBaselineAssertions(ctx context.Context, direction Direction, parts *jsonOutputParts, current Value, limits, currentLimits Limits) bool {
	if ctx.Err() != nil || validator.projection.full {
		return false
	}
	if len(validator.assertions) == 0 {
		return true
	}
	if limits == currentLimits && current.IsObject() {
		reader := newNativeComparisonReader(current)
		after, err := current.readObjectView(reader)
		if err == nil && validator.projection.matches(parts, after) {
			return ctx.Err() == nil
		}
	}
	fields := make(map[string]JSONOutput, len(validator.projection.keys))
	for _, key := range validator.projection.keys {
		if field, ok := parts.nativeField(key); ok {
			fields[key] = JSONLeaf(parts.readNativeField(field))
		}
	}
	projected, err := JSONObject(fields).Encode(ctx)
	return err == nil && validator.validateAssertions(ctx, direction, newInputView(projected), limits) == nil
}

func (parts *jsonOutputParts) nativeField(key string) (nativeWireField, bool) {
	index, ok := slices.BinarySearchFunc(parts.nativeFields, key, func(field nativeWireField, key string) int { return strings.Compare(field.key, key) })
	if !ok {
		return nativeWireField{}, false
	}
	return parts.nativeFields[index], true
}

func (projection wireAssertionProjection) matches(parts *jsonOutputParts, current *objectFieldView) bool {
	for _, key := range projection.keys {
		before, wasPresent := parts.nativeField(key)
		after, isPresent := current.readMember(key)
		if isPresent != wasPresent || isPresent && !parts.matchesNativeField(before, after.raw) {
			return false
		}
	}
	return true
}

func (parts *jsonOutputParts) reconcileFields(ctx context.Context, direction Direction, original, after Value, policy NativePolicy, limits Limits, schema *wireSchemaPlan) (Value, wireEmissionProof) {
	var noProof wireEmissionProof
	if ctx.Err() != nil || !original.IsObject() || !after.IsObject() || limits.Depth < 2 || limits.Nodes <= 1+len(parts.nativeFields) {
		return Value{}, noProof
	}
	checkLimits := func(value Value) bool {
		if scope := scopedWireValidation(ctx); scope != nil {
			if checked, _, _ := scope.hasRootProof(spanIdentity(value.raw), limits); checked {
				return true
			}
		}
		return checkValueLimits(value, limits) == nil
	}
	if parts.matches(after.raw) {
		if checkLimits(original) {
			return original, noProof
		}
		return Value{}, noProof
	}
	if parts.matches(original.raw) {
		if checkLimits(after) {
			return after, noProof
		}
		return Value{}, noProof
	}
	trace, _ := ctx.Value(materializationTraceKey{}).(*MaterializationTrace)
	region := EngineRegion{Direction: direction, Stage: "native"}
	reader := valueReader{isBorrowed: true, trace: trace, region: region}
	beforeNative, err := original.readObjectWithin(&reader)
	if err != nil {
		return Value{}, noProof
	}
	afterFields, err := after.readObjectWithin(&reader)
	if err != nil {
		return Value{}, noProof
	}
	state := nativeReconciler{ctx: ctx, policy: policy, limits: limits, deferred: max(original.Len(), parts.bytes, after.Len()) >= 64<<10, trace: trace, region: region, nodes: 1}
	result := make(map[string]JSONOutput, max(len(beforeNative), len(afterFields)))
	for key, value := range beforeNative {
		result[key] = JSONLeaf(value)
	}
	unchanged := len(parts.nativeFields) == len(afterFields)
	fullyMapped := len(beforeNative) == len(parts.nativeFields)
	remaining := len(afterFields)
	for _, field := range parts.nativeFields {
		if ctx.Err() != nil {
			return Value{}, noProof
		}
		afterValue, newExists := afterFields[field.key]
		originalValue, originalExists := beforeNative[field.key]
		if newExists {
			remaining--
		}
		if newExists && parts.matchesNativeField(field, afterValue.raw) {
			state.nodes++
			if fullyMapped && (!originalExists || !equalNativeRootMembers(originalValue, afterValue, &reader)) {
				fullyMapped = false
			}
			continue
		}
		oldValue := parts.readNativeField(field)
		fullyMapped = fullyMapped && originalExists && equalNativeRootMembers(originalValue, oldValue, &reader)
		if !newExists {
			unchanged = false
			delete(result, field.key)
			continue
		}
		unchanged = unchanged && equalNativeRootMembers(oldValue, afterValue, &reader)
		mapped, err := state.merge(originalValue, oldValue, afterValue, "/"+escapePointer(field.key), 2)
		if err != nil {
			return Value{}, noProof
		}
		if !mapped.IsZero() {
			result[field.key] = mapped
		}
	}
	if unchanged && remaining == 0 && checkLimits(original) {
		return original, noProof
	}
	if fullyMapped && checkLimits(after) {
		return after, noProof
	}
	if remaining != 0 {
		for key, value := range afterFields {
			if _, exists := parts.nativeField(key); !exists {
				result[key] = JSONLeaf(value)
			}
		}
	}
	if state.nodes > limits.Nodes {
		return Value{}, noProof
	}
	meter := valueTokenMeter{domain: "wire", limits: limits}
	patched := jsonOutputParts{trace: trace, region: region, meter: &meter, forward: newWireForwardCheck(ctx, schema)}
	if err := patched.collectSchema(ctx, JSONObject(result), schema); err != nil || patched.bytes > limits.BufferBytes || patched.meterErr != nil {
		return Value{}, noProof
	}
	if patched.matches(after.raw) {
		patched.emitted = spanIdentity(after.raw)
		return after, patched.wireProof(limits)
	}
	value, err := patched.encode(ctx)
	if err != nil {
		return Value{}, noProof
	}
	return value, patched.wireProof(limits)
}

func equalNativeRootMembers(left, right Value, reader *valueReader) bool {
	return (max(left.Len(), right.Len()) > requestViewMinBytes || equalValues(left, right)) && equalNativeValuesWithin(left, right, reader, reader)
}
