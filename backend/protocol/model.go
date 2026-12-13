package protocol

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/bytedance/sonic/decoder"
	"github.com/elysia-api/backend/protocol/diagnostic"
)

// --- model.go ---

const SemanticSchemaVersion = ProtocolCoreVersion

// Direction, Identity, and Scope are owned by protocol/diagnostic and aliased here.
type (
	Direction = diagnostic.Direction
	Identity  = diagnostic.Identity
	Scope     = diagnostic.Scope
)

const (
	DecodeRequest       = diagnostic.DecodeRequest
	EncodeRequest       = diagnostic.EncodeRequest
	DecodeResponse      = diagnostic.DecodeResponse
	EncodeResponse      = diagnostic.EncodeResponse
	DecodeEvent         = diagnostic.DecodeEvent
	EncodeEvent         = diagnostic.EncodeEvent
	DecodeClientEvent   = diagnostic.DecodeClientEvent
	EncodeUpstreamEvent = diagnostic.EncodeUpstreamEvent
)

func isEventDirection(direction Direction) bool {
	return direction == DecodeEvent || direction == EncodeEvent || direction == DecodeClientEvent || direction == EncodeUpstreamEvent
}

func isEventDecoder(direction Direction) bool {
	return direction == DecodeEvent || direction == DecodeClientEvent
}

func eventEncoder(direction Direction) Direction {
	if direction == DecodeClientEvent || direction == EncodeUpstreamEvent {
		return EncodeUpstreamEvent
	}
	return EncodeEvent
}

func eventDecoder(direction Direction) Direction {
	if direction == EncodeUpstreamEvent || direction == DecodeClientEvent {
		return DecodeClientEvent
	}
	return DecodeEvent
}

// Provenance records where a node was parsed; Path is an RFC 6901 pointer.
type Provenance struct {
	Protocol  Identity  `json:"protocol"`
	Direction Direction `json:"direction"`
	Path      string    `json:"path"`
	Scope     Scope     `json:"scope,omitzero"`
}

// Native contains an immutable source snapshot, not a second semantic model.
type Native struct {
	Source           Provenance            `json:"source"`
	Value            Value                 `json:"value"`
	RequestContext   *NativeRequestContext `json:"requestContext,omitempty"`
	requestWorkspace *requestEncodingWorkspace
	responseSnapshot *responseReplaySnapshot
}

// NativeRequestContext preserves decoder inputs that are absent from the wire body.
type NativeRequestContext struct {
	Scope               Scope  `json:"scope,omitzero"`
	Values              Object `json:"values,omitempty"`
	InterleavedThinking bool   `json:"interleavedThinking,omitempty"`
}

// NodeKind identifies a semantic item independently of its native type name.
type NodeKind string

const (
	MessageNode    NodeKind = "message"
	TextNode       NodeKind = "text"
	ImageNode      NodeKind = "image"
	AudioNode      NodeKind = "audio"
	VideoNode      NodeKind = "video"
	DocumentNode   NodeKind = "document"
	ReasoningNode  NodeKind = "reasoning"
	RefusalNode    NodeKind = "refusal"
	ToolCallNode   NodeKind = "tool_call"
	ToolResultNode NodeKind = "tool_result"
	// ServerToolNode records execution owned by the upstream provider. It is
	// never a request for the client or the Agent to execute a local tool.
	ServerToolNode NodeKind = "server_tool"
	OpaqueNode     NodeKind = "opaque"
)

// InputKind distinguishes function JSON from free text without coercion.
type InputKind string

// ReasoningForm distinguishes visible text, summaries and structured reasoning.
type ReasoningForm string

const (
	SummaryReasoning    ReasoningForm = "summary"
	StructuredReasoning ReasoningForm = "structured"
)

const (
	JSONInput InputKind = "json"
	TextInput InputKind = "text"
)

// ToolInput carries the actual input value; free text is always a JSON string.
type ToolInput struct {
	Kind  InputKind `json:"kind"`
	Value Value     `json:"value,omitzero"`
}

// Resource identifies a provider-scoped file, audio, container, cache, session
// or signature. Inline media bytes are payloads rather than resource handles.
type Resource struct {
	Kind  string `json:"kind"`
	ID    Value  `json:"id"`
	Scope Scope  `json:"scope"`
}

// CacheIntent preserves a declared cache policy without enabling caching.
// Kind is breakpoint, key, retention, resource, mode, options.ttl or prewarm;
// Location identifies its scope.
// Breakpoint Value holds the policy object without ttl. TTL is the only owner
// of that field: absent removes it, while an explicit null remains null.
// mode is the provider's explicit/implicit selector and options.ttl is its
// minimum lifetime, kept distinct from retention (a maximum) and from the
// breakpoint TTL because the three are independent wire settings.
type CacheIntent struct {
	Kind     string    `json:"kind"`
	Location string    `json:"location"`
	Value    Value     `json:"value,omitzero" jsonschema_description:"For breakpoints: the cache policy object without ttl, or explicit null. No cache intent means no cache policy is added."`
	TTL      Value     `json:"ttl,omitzero" jsonschema_description:"Breakpoint TTL has one semantic owner here. Missing removes the wire ttl; explicit null remains null. Never also place ttl inside value."`
	Resource *Resource `json:"resource,omitempty"`
}

// Node is one ordered content item. Tool calls and results occupy their original
// positions in Children instead of a separate, independently mutable list.
// Tool result status separates failure from payload. payloadForm=result_envelope
// marks a payload with independent error/output members and additional data.
type Node struct {
	rangeAssociation string
	Metadata         []ResponseMetadata `json:"metadata,omitempty"`
	Kind             NodeKind           `json:"kind"`
	// ReasoningForm distinguishes provider summaries from visible thinking.
	// Summaries keep their ordered text parts in Children, never in Payload.
	ReasoningForm ReasoningForm `json:"reasoningForm,omitempty"`
	// Structured reasoning keeps visible text parts separate from summary
	// Children. nil means absent content; a non-nil empty slice means content:[].
	ReasoningContent []Node        `json:"reasoningContent,omitzero"`
	Role             Value         `json:"role,omitzero"`
	ID               Value         `json:"id,omitzero"`
	CallID           Value         `json:"callId,omitzero"`
	Name             Value         `json:"name,omitzero"`
	Status           Value         `json:"status,omitzero"`
	Payload          Value         `json:"payload,omitzero"`
	Input            *ToolInput    `json:"input,omitempty"`
	Children         []Node        `json:"children,omitempty"`
	Cache            []CacheIntent `json:"cache,omitempty"`
	Resources        []Resource    `json:"resources,omitempty"`
	Attributes       Object        `json:"attributes,omitempty"`
	Source           *Provenance   `json:"source,omitempty"`
	Native           *Native       `json:"native,omitempty"`
}

// ToolKind describes the client's execution responsibility, not its wire type.
type ToolKind string

const (
	FunctionTool ToolKind = "function"
	FreeTextTool ToolKind = "free_text"
	ServerTool   ToolKind = "server"
	OpaqueTool   ToolKind = "opaque"
)

// Tool defines an available tool. The gateway does not execute client tools.
type Tool struct {
	Kind        ToolKind `json:"kind"`
	Name        Value    `json:"name,omitzero"`
	Description Value    `json:"description,omitzero"`
	InputSchema Value    `json:"inputSchema,omitzero"`
	Format      Value    `json:"format,omitzero"`
	// Options preserves raw strict and eager_input_streaming hints. strictDefault
	// records the source's automatic or disabled behavior when strict is missing or null.
	Options Object        `json:"options,omitempty"`
	Cache   []CacheIntent `json:"cache,omitempty"`
	Native  *Native       `json:"native,omitempty"`
}

// Request has one ordered content history. Parameters are named semantic
// fields, not an automatic pass-through container for unknown wire extensions.
type Request struct {
	verdict               *requestVerdict
	nativeProof           *nativeRequestProof
	continuationInput     *continuationInput
	continuationsAccepted bool
	SchemaVersion         int              `json:"schemaVersion"`
	Source                Identity         `json:"source"`
	Model                 Value            `json:"model,omitzero"`
	Content               []Node           `json:"content"`
	Tools                 []Tool           `json:"tools,omitempty"`
	ToolChoice            Value            `json:"toolChoice,omitzero"`
	Parameters            Object           `json:"parameters,omitempty"`
	OutputLimitDefault    bool             `json:"outputLimitDefault,omitempty"`
	Reasoning             *ReasoningIntent `json:"reasoning,omitempty"`
	Cache                 []CacheIntent    `json:"cache,omitempty"`
	Resources             []Resource       `json:"resources,omitempty"`
	Native                *Native          `json:"native,omitempty"`
	ClientOutput          *ClientOutput    `json:"clientOutput,omitempty"`
}

// ClientOutput describes delivery to the caller, independently of generation.
// RawStreamOptions retains absent/null and extensions for same-wire replay.
type ClientOutput struct {
	// RequireContinuationState requests client-visible recovery when protected state exists.
	RequireContinuationState bool                    `json:"requireContinuationState,omitempty"`
	CollectUsage             bool                    `json:"collectUsage,omitempty"`
	IncludeUsage             *bool                   `json:"includeUsage,omitempty"`
	RawStreamOptions         Value                   `json:"rawStreamOptions,omitzero"`
	ResponsesStorage         *ResponsesStorageIntent `json:"responsesStorage,omitempty"`
}

// ResponsesStorageIntent describes API response retrieval, independently of
// usage logs and authenticated continuation fragments.
type ResponsesStorageIntent struct {
	SourceCodec      string `json:"sourceCodec,omitempty"`
	RequestedUnknown bool   `json:"requestedUnknown,omitempty"`
	EffectiveUnknown bool   `json:"effectiveUnknown,omitempty"`
	Raw              Value  `json:"raw,omitzero"`
	Requested        bool   `json:"requested"`
	Effective        bool   `json:"effective"`
}

// CounterOrigin distinguishes observed counts from estimates.
type CounterOrigin string

const (
	ObservedCount CounterOrigin = "observed"
	InferredCount CounterOrigin = "inferred"
	// PlaceholderCount exists only in a client projection, never provider billing.
	PlaceholderCount CounterOrigin = "placeholder"
)

// Counter represents a present count, including zero. A nil *Counter is absent.
type Counter struct {
	Count  int64         `json:"count"`
	Origin CounterOrigin `json:"origin"`
}

// Usage normalizes input to include cached reads and cache creation tokens.
// Details retains declared provider counters without inventing missing totals.
type Usage struct {
	// ExecutionSpeed is an observed execution mode, independent of service tier.
	// Absent and explicit null retain distinct reporting states.
	ExecutionSpeed Value `json:"executionSpeed,omitzero"`
	// Executions is an ordered, complete execution-usage snapshot. Its counters
	// never augment parent totals implicitly; excluded does not mean billable.
	Executions Value `json:"executions,omitzero"`
	// Attribution is a canonical snapshot of items and requestFields buckets.
	// Their input/output/cacheRead/cacheCreation counts already belong to model
	// totals and must never be added a second time.
	Attribution Value `json:"attribution,omitzero"`
	// CacheBilling retains canonical billed/observed cache allocation evidence.
	CacheBilling  Value              `json:"cacheBilling,omitzero"`
	Input         *Counter           `json:"input,omitempty"`
	Output        *Counter           `json:"output,omitempty"`
	Total         *Counter           `json:"total,omitempty"`
	CacheRead     *Counter           `json:"cacheRead,omitempty"`
	CacheCreation *Counter           `json:"cacheCreation,omitempty"`
	Details       map[string]Counter `json:"details,omitempty"`
}

// Response is the ordered result of one generation operation.
type Response struct {
	rangeOrigin   *Response
	nativeProof   *nativeResponseProof
	Metadata      []ResponseMetadata `json:"metadata,omitempty"`
	SchemaVersion int                `json:"schemaVersion"`
	Source        Identity           `json:"source"`
	ID            Value              `json:"id,omitzero"`
	Model         Value              `json:"model,omitzero"`
	Status        Value              `json:"status,omitzero"`
	Content       []Node             `json:"content"`
	Usage         *Usage             `json:"usage,omitempty"`
	Error         Value              `json:"error,omitzero"`
	Attributes    Object             `json:"attributes,omitempty"`
	Native        *Native            `json:"native,omitempty"`
}

// --- client_output.go ---

func ValidateToolStreamOption(value Value, path string) error {
	if value.IsZero() || value.IsNull() {
		return nil
	}
	var enabled bool
	if value.Decode(&enabled) != nil {
		return streamIssue(InvalidInput, path, "tool input streaming preference must be a boolean or null")
	}
	return nil
}

// --- contract.go ---

func DecodeRequestContract(raw []byte) (*Request, error) {
	return decodeRequestContract(raw, SemanticSchemaVersion)
}

func decodeRequestContract(raw []byte, coreVersion int) (*Request, error) {
	var request Request
	if err := decodeContract(raw, &request); err != nil {
		return nil, err
	}
	if request.SchemaVersion != coreVersion {
		return nil, fmt.Errorf("unsupported semantic schemaVersion %d", request.SchemaVersion)
	}
	return &request, nil
}

func decodeContract(raw []byte, target any) error {
	return decodeContractText(string(raw), target)
}

func decodeContractText(raw string, target any) error {
	reader := decoder.NewDecoder(raw)
	reader.DisallowUnknownFields()
	reader.UseNumber()
	reader.CopyString()
	reader.ValidateString()
	if err := reader.Decode(target); err != nil {
		return err
	}
	if err := reader.CheckTrailings(); err != nil {
		return fmt.Errorf("expected one JSON document")
	}
	return nil
}

// --- core_read_context.go ---

const provenanceReadCapacity = 2

// Normalization keeps its original owner, including the uncached nil path.
// Provenance reuse belongs only to one immutable response encoding invocation.
type coreReadContext struct {
	cache      *semanticCache
	provenance *provenanceReadMemo
}

func (reader coreReadContext) readLeaf(value Value, pointer []string) (JSONOutput, error) {
	return readCoreLeaf(value, pointer, reader.cache)
}

type provenanceReadEntry struct {
	source Provenance
	node   jsonOutputNode
}

type provenanceReadMemo struct {
	entries *[provenanceReadCapacity]provenanceReadEntry
	count   int
}

func (memo *provenanceReadMemo) readProvenance(source Provenance) (JSONOutput, bool) {
	for index := range memo.count {
		entry := &memo.entries[index]
		if entry.source == source {
			// Capture authority may tag a root; immutable children can be shared.
			node := entry.node
			return JSONOutput{node: &node}, true
		}
	}
	return JSONOutput{}, false
}

func (memo *provenanceReadMemo) retainProvenance(source Provenance, output JSONOutput) {
	if memo.count == provenanceReadCapacity {
		return
	}
	if memo.entries == nil {
		memo.entries = new([provenanceReadCapacity]provenanceReadEntry)
	}
	memo.entries[memo.count] = provenanceReadEntry{source: source, node: *output.node}
	memo.count++
}

func (memo *provenanceReadMemo) release() {
	if memo != nil {
		memo.entries = nil
		memo.count = 0
	}
}

// --- core_slot_path.go ---

type coreSlotPath struct {
	parts []uint32
	text  []string
	tape  *vmTape
}

const coreSlotIndexBit = 1 << 31

func compileCorePointerPart(text string) uint32 {
	if field := coreFieldIDForKey(text); field != 0 {
		return uint32(field)
	}
	if index, err := strconv.ParseUint(text, 10, 31); err == nil && strconv.FormatUint(index, 10) == text {
		return uint32(index) | coreSlotIndexBit
	}
	return 0
}

func (path coreSlotPath) tail() coreSlotPath {
	return coreSlotPath{parts: path.parts[1:], text: path.text[1:], tape: path.tape}
}

func (path coreSlotPath) index(length int) (int, error) {
	part := path.parts[0]
	if part&coreSlotIndexBit == 0 {
		return coreArrayIndex(path.text[0], length)
	}
	index := int(part &^ coreSlotIndexBit)
	if index >= length {
		return -1, nil
	}
	return index, nil
}

func (path coreSlotPath) field() coreFieldID {
	if path.parts[0]&coreSlotIndexBit != 0 {
		return 0
	}
	return coreFieldID(path.parts[0])
}

func coreFallbackSlot(output JSONOutput, err error) (vmVal, error) {
	return vmRegister(plannedOutput{output, normalizedOutputBytes(output)}), err
}

func coreScalarSlot(value vmVal, path coreSlotPath) (vmVal, error) {
	if len(path.parts) != 0 {
		return vmVal{}, fmt.Errorf("JSON pointer traverses a scalar")
	}
	return value, nil
}

func (tape *vmTape) coreOutput(value vmVal) JSONOutput {
	var result JSONOutput
	var err error
	switch value.coreKind() {
	case vmCoreNode:
		result, err = tape.reader.readNode(*(*Node)(value.ref), nil)
	case vmCoreNodes:
		result, err = tape.reader.readNodeSlice(*(*[]Node)(value.ref), nil)
	case vmCoreTool:
		result, err = tape.reader.readTool(*(*Tool)(value.ref), nil)
	case vmCoreTools:
		result, err = tape.reader.readToolSlice(*(*[]Tool)(value.ref), nil)
	}
	if err != nil {
		panic("validated Core slot could not be expanded: " + err.Error())
	}
	return result
}

func (tape *vmTape) coreArrayItem(value vmVal, index int) (vmVal, bool) {
	switch value.coreKind() {
	case vmCoreNodes:
		items := *(*[]Node)(value.ref)
		if index < len(items) {
			return vmCoreNodeValue(tape, &items[index]), true
		}
	case vmCoreTools:
		items := *(*[]Tool)(value.ref)
		if index < len(items) {
			return vmCoreToolValue(tape, &items[index]), true
		}
	}
	return vmVal{}, false
}

func vmCoreNodeValue(tape *vmTape, value *Node) vmVal {
	return vmCoreReference(vmCoreNode, unsafe.Pointer(value), coreSlotBytes(tape, vmCoreNode, value))
}

func vmCoreToolValue(tape *vmTape, value *Tool) vmVal {
	return vmCoreReference(vmCoreTool, unsafe.Pointer(value), coreSlotBytes(tape, vmCoreTool, value))
}

func vmCoreNodeSliceValue(tape *vmTape, value *[]Node) vmVal {
	return vmCoreReference(vmCoreNodes, unsafe.Pointer(value), coreSlotBytes(tape, vmCoreNodes, value))
}

func vmCoreToolSliceValue(tape *vmTape, value *[]Tool) vmVal {
	return vmCoreReference(vmCoreTools, unsafe.Pointer(value), coreSlotBytes(tape, vmCoreTools, value))
}

func coreSlotBytes[T Node | []Node | Tool | []Tool](tape *vmTape, kind vmCoreKind, value *T) int {
	meter := typedMeter{limits: Limits{Depth: typedMeterTraversalDepth, BufferBytes: 1<<31 - 1, Nodes: 1<<31 - 1}, cache: tape.reader.cache, coreSlotStrings: true}
	var fits bool
	switch selected := any(value).(type) {
	case *Node:
		fits = meter.measureCoreNode(*selected)
	case *[]Node:
		fits = meter.measureCoreNodes(*selected)
	case *Tool:
		fits = meter.measureCoreTool(*selected)
	case *[]Tool:
		fits = meter.measureCoreTools(*selected)
	}
	if !fits {
		return normalizedOutputBytes(tape.coreOutput(vmCoreReference(kind, unsafe.Pointer(value), 0)))
	}
	return meter.bytes
}

// --- core_version.go ---

func (compiled *Compiled) CoreVersion() int {
	return compiled.packagePlan.coreVersion
}

// --- diagnostic.go ---

type (
	Severity           = diagnostic.Severity
	IssueCode          = diagnostic.IssueCode
	ConversionIssue    = diagnostic.ConversionIssue
	DiagnosticSink     = diagnostic.DiagnosticSink
	ConversionError    = diagnostic.ConversionError
	VerificationKind   = diagnostic.VerificationKind
	VerificationReport = diagnostic.VerificationReport
	VerificationCheck  = diagnostic.VerificationCheck
)

const (
	SeverityError   = diagnostic.SeverityError
	SeverityWarning = diagnostic.SeverityWarning
	SeverityInfo    = diagnostic.SeverityInfo

	InvalidDefinition         = diagnostic.InvalidDefinition
	InvalidInput              = diagnostic.InvalidInput
	UnsupportedCapability     = diagnostic.UnsupportedCapability
	UnsupportedNative         = diagnostic.UnsupportedNative
	ResourceScopeMismatch     = diagnostic.ResourceScopeMismatch
	InvalidAssociation        = diagnostic.InvalidAssociation
	InvalidMutation           = diagnostic.InvalidMutation
	LimitExceeded             = diagnostic.LimitExceeded
	VerificationRequired      = diagnostic.VerificationRequired
	VerificationMismatch      = diagnostic.VerificationMismatch
	IncompleteCoverage        = diagnostic.IncompleteCoverage
	UpstreamContractViolation = diagnostic.UpstreamContractViolation
	ConversionDegraded        = diagnostic.ConversionDegraded
	ConversionNormalized      = diagnostic.ConversionNormalized
	ConversionRejected        = diagnostic.ConversionRejected
	ContinuationUnavailable   = diagnostic.ContinuationUnavailable
	ExecutionCancelled        = diagnostic.ExecutionCancelled
	ExecutionTimeout          = diagnostic.ExecutionTimeout

	OfflineVerification  = diagnostic.OfflineVerification
	UpstreamVerification = diagnostic.UpstreamVerification
)

// AppendDiagnostics retains emission order and distinct stages, revisions and
// outcomes while folding repeated observations from stream frames.
func AppendDiagnostics(existing []ConversionIssue, incoming ...ConversionIssue) []ConversionIssue {
	return diagnostic.AppendDiagnostics(existing, incoming...)
}

// IssuesError converts blocking issues into an error without hiding warnings
// from the caller's original diagnostic list.
func IssuesError(issues []ConversionIssue) error {
	return diagnostic.IssuesError(issues)
}

// candidateFailure only marks deliberate target-specific conversion failures.
// Authored reject rules and unclassified failures remain request-wide.
func candidateFailure(err error) error {
	var failure *ConversionError
	if errors.As(err, &failure) {
		failure.CandidateOnly = true
	}
	return err
}

// --- diagnostic_path.go ---

type diagnosticPath []byte

func (path diagnosticPath) suffix(suffix string) diagnosticPath { return append(path, suffix...) }
func (path diagnosticPath) index(index int) diagnosticPath {
	return strconv.AppendInt(append(path, '/'), int64(index), 10)
}
func (path diagnosticPath) String() string { return string(path) }

// --- failure_observation.go ---

func compileFailureObservation(expression *Expression, direction Direction, path string, compiler *expressionCompiler) (runtimeExpression, error) {
	if expression == nil {
		return runtimeExpression{}, nil
	}
	path += "/failureObservation"
	if direction != DecodeEvent {
		return runtimeExpression{}, fmt.Errorf("%s: requires upstream event decoding", path)
	}
	plan, err := compiler.compilePlan(*expression, path, expressionScope{}, 1)
	if err != nil {
		return runtimeExpression{}, err
	}
	if !isAssignable(plan.expression.result, ObjectType) || !localProjectionCondition(plan) {
		return runtimeExpression{}, fmt.Errorf("%s: requires an object from local input without execution state", path)
	}
	return compiler.compileRuntimeExpression(plan)
}

func (compiled *Compiled) observeRejectedFrame(ctx context.Context, frame Value, rejection error) error {
	plan := compiled.mappings[DecodeEvent].failureObservation
	var resourceLimit *ResourceLimitError
	if !plan.isBound() || ctx.Err() != nil || errors.As(rejection, &resourceLimit) {
		return rejection
	}
	state := evaluation{ctx: ctx, input: frame, root: frame, budget: &evaluationBudget{limits: compiled.limits, stepLimit: compiled.limits.Nodes}}
	state.observeDocument(ctx, DecodeEvent)
	output, err := plan.build(state)
	if err != nil {
		return errors.Join(rejection, compiled.runtimeError(DecodeEvent, err))
	}
	if err := checkPlannedOutputLimits(output, compiled.limits, "failure_observation"); err != nil {
		return errors.Join(rejection, compiled.runtimeError(DecodeEvent, err))
	}
	observed, err := output.materialize(ctx)
	if err != nil {
		return errors.Join(rejection, compiled.runtimeError(DecodeEvent, err))
	}
	if observed.IsZero() || observed.IsNull() {
		return rejection
	}
	var outcome struct {
		Error  Value `json:"error"`
		Status Value `json:"status"`
	}
	if err := decodeContract(observed.Bytes(), &outcome); err != nil {
		return errors.Join(rejection, compiled.runtimeError(DecodeEvent, err))
	}
	response := &Response{Error: outcome.Error, Status: outcome.Status}
	return errors.Join(CheckGenerationOutcome(response), rejection)
}

// --- generation_outcome.go ---

type GenerationFailure struct {
	Payload Value
	Status  Value
}

func (failure *GenerationFailure) Error() string {
	if !failure.Payload.IsZero() && !failure.Payload.IsNull() {
		var message string
		if failure.Payload.Decode(&message) == nil {
			return "upstream generation failed: " + message
		}
		fields, err := failure.Payload.ReadObject()
		if err == nil {
			public := Object{}
			for _, key := range []string{"category", "message", "code", "param"} {
				if !fields[key].IsNull() && fields[key].Decode(&message) == nil {
					public[key] = fields[key]
				}
			}
			value, _ := EncodeValue(public)
			return "upstream generation failed: " + string(value.Bytes())
		}
	}
	return fmt.Sprintf("upstream generation ended with status %s", failure.Status.Bytes())
}

// CheckGenerationOutcome is for execution consumers. Definition verification
// can still round-trip error responses as valid, deliberately failing outcomes.
func CheckGenerationOutcome(response *Response) error {
	return checkGenerationValues(response.Error, response.Status)
}

func checkGenerationValues(failure, status Value) error {
	if (!failure.IsZero() && !failure.IsNull()) || status.IsString("failed") || status.IsString("cancelled") || status.IsString("canceled") {
		return &GenerationFailure{Payload: failure, Status: status}
	}
	return nil
}

// --- item_identities.go ---

const itemIdentityKinds = 3

// ItemIdentities associates late item/call IDs with their original stream index.
// Each response owns one instance; associations never merge two existing items.
type ItemIdentities struct {
	aliases map[string]string
	limit   int
	bytes   int
}

// NewItemIdentities bounds aliases independently of retained item payloads.
func NewItemIdentities(maxItems int) *ItemIdentities {
	return &ItemIdentities{aliases: map[string]string{}, limit: maxItems * itemIdentityKinds}
}

// Parent resolves an existing association without minting an alias for an orphan.
func (index *ItemIdentities) Parent(value Value) (string, error) {
	if value.IsZero() {
		return "", nil
	}
	id, err := readString(value)
	if err != nil || id == "" || index.aliases["item:"+id] == "" {
		return "", streamIssue(InvalidAssociation, "/parentId", "parent must reference an already started item")
	}
	return index.aliases["item:"+id], nil
}

// Resolve returns a stable key and records only unambiguous new aliases.
func (index *ItemIdentities) Resolve(event Event) (string, error) {
	return index.resolve(event.ItemID, event.CallID, event.Index)
}

func (index *ItemIdentities) resolve(itemID, callID Value, ordinal *int) (string, error) {
	key, aliases, err := resolveItemAliases(index.aliases, nil, itemID, callID, ordinal, index.limit)
	if err != nil {
		return "", err
	}
	for _, alias := range aliases.values[:aliases.count] {
		index.aliases[alias] = key
		index.bytes += len(alias)
	}
	return key, nil
}

func readItemAlias(aliases, pending map[string]string, id string) string {
	if pending != nil {
		if key := pending[id]; key != "" {
			return key
		}
	}
	return aliases[id]
}

type itemAliasList struct {
	values [itemIdentityKinds]string
	count  int
}

func resolveItemAliases(aliases, pending map[string]string, itemID, callID Value, ordinal *int, limit int) (string, itemAliasList, error) {
	var storage [itemIdentityKinds]string
	identities := storage[:0]
	for _, entry := range []struct {
		prefix string
		value  Value
	}{{"item:", itemID}, {"call:", callID}} {
		if !entry.value.IsZero() {
			id, err := readString(entry.value)
			if err != nil || id == "" {
				return "", itemAliasList{}, streamIssue(InvalidAssociation, "/itemId", "item/call identity must be a nonempty string")
			}
			identities = append(identities, entry.prefix+id)
		}
	}
	if ordinal != nil {
		identities = append(identities, "index:"+strconv.Itoa(*ordinal))
	}
	if len(identities) == 0 {
		return "", itemAliasList{}, streamIssue(InvalidAssociation, "/itemId", "item has no identity")
	}
	key := ""
	for _, id := range identities {
		if previous := readItemAlias(aliases, pending, id); previous != "" {
			if key != "" && key != previous {
				return "", itemAliasList{}, streamIssue(InvalidAssociation, "/itemId", "event links two distinct items")
			}
			key = previous
		}
	}
	if key == "" {
		key = identities[0]
	}
	newAliases := 0
	for _, id := range identities {
		if readItemAlias(aliases, pending, id) == "" {
			newAliases++
		}
	}
	if len(aliases)+len(pending)+newAliases > limit {
		return "", itemAliasList{}, streamIssue(LimitExceeded, "/itemId", "too many item aliases")
	}
	var additions itemAliasList
	for _, id := range identities {
		if readItemAlias(aliases, pending, id) == "" {
			additions.values[additions.count] = id
			additions.count++
		}
	}
	return key, additions, nil
}

// --- metadata_array.go ---

func mergeArrayDeltas(initial Value, deltas []Value) (Value, error) {
	var entries []Value
	if err := initial.Decode(&entries); err != nil {
		return Value{}, err
	}
	for _, value := range deltas {
		var next []Value
		if err := value.Decode(&next); err != nil {
			return Value{}, err
		}
		entries = append(entries, next...)
	}
	return EncodeValue(entries)
}

// --- model_discovery.go ---

type ModelDiscovery struct {
	CursorParameter string `json:"cursorParameter,omitempty"`
}

// DiscoveredModel contains catalog metadata, never inferred LLM capabilities.
type DiscoveredModel struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	MaxTokens int    `json:"maxTokens,omitempty"`
}

// ModelPage is the result of an independently compiled discovery mapping.
// Empty Next ends pagination; an empty model array is a valid terminal page.
type ModelPage struct {
	Models  []DiscoveredModel `json:"models"`
	Next    string            `json:"next,omitempty"`
	HasMore bool              `json:"hasMore,omitempty"`
}

// ModelSample supplies evidence for one catalog operation. An omitted direction
// means decode_response; encode_response proves the client catalog contract.
type ModelSample struct {
	ID        string    `json:"id"`
	Operation string    `json:"operation"`
	Direction Direction `json:"direction,omitempty"`
	Input     Value     `json:"input"`
	Expected  Value     `json:"expected"`
}

var modelPageSchema = ValueSchema{Type: ObjectType, Required: []string{"models"}, Properties: map[string]ValueSchema{
	"models": {Type: ArrayType, Items: &ValueSchema{Type: ObjectType, Required: []string{"id"}, Properties: map[string]ValueSchema{
		"id": {Type: StringType}, "name": {Type: StringType}, "maxTokens": {Type: IntegerType},
	}}},
	"next":    {Type: StringType, Nullable: true},
	"hasMore": {Type: BooleanType},
}}

func checkModelCursor(operation Operation) error {
	cursor := operation.Models.CursorParameter
	if cursor != "" {
		_, isStatic := operation.Query[cursor]
		if strings.TrimSpace(cursor) != cursor || strings.ContainsAny(cursor, "\r\n") || isCredentialField(cursor) || isStatic || (operation.Auth.Location == "query" && cursor == operation.Auth.Name) {
			return fmt.Errorf("pagination conflicts with static routing or credentials")
		}
	}
	return nil
}

func (compiled *Compiled) prepareModelEvidence(samples []ModelSample) error {
	if len(compiled.modelMappings) > 0 {
		validator, err := compileValueSchema(&modelPageSchema, compiled.limits)
		if err != nil {
			return err
		}
		compiled.modelPageValidator = validator
	}
	seen := map[string]bool{}
	for _, sample := range samples {
		_, exists := compiled.modelMappings[sample.Operation]
		if sample.Direction == EncodeResponse {
			_, exists = compiled.modelEncoders[sample.Operation]
		}
		if sample.ID == "" || seen[sample.ID] || !exists || sample.Input.IsZero() || sample.Expected.IsZero() ||
			(sample.Direction != "" && sample.Direction != DecodeResponse && sample.Direction != EncodeResponse) {
			return fmt.Errorf("invalid model sample identity, operation or assertion")
		}
		seen[sample.ID] = true
	}
	return nil
}

// DecodeModelPage uses the same evaluator and resource limits as generation.
// Invalid catalog entries fail the whole page instead of silently disappearing.
func (compiled *Compiled) DecodeModelPage(ctx context.Context, operation string, input Value) (ModelPage, error) {
	var page ModelPage
	mapping, exists := compiled.modelMappings[operation]
	if !exists {
		return page, fmt.Errorf("protocol has no model discovery decoder for %q", operation)
	}
	var output Value
	var err error

	output, err = compiled.executePackageModelMapping(ctx, operation, mapping, input)

	if err != nil {
		return page, err
	}
	if err := compiled.modelPageValidator.validate(output, "/models", compiled.limits); err != nil {
		return page, err
	}
	if err := decodeContract(output.Bytes(), &page); err != nil {
		return page, err
	}
	return page, compiled.validateModelPage(operation, page)
}

func (compiled *Compiled) validateModelPage(operation string, page ModelPage) error {
	if page.Models == nil || len(page.Models) > compiled.limits.StateItems {
		return fmt.Errorf("model page requires a bounded models array")
	}
	if page.HasMore && strings.TrimSpace(page.Next) == "" {
		return fmt.Errorf("model page requires a continuation cursor when hasMore is true")
	}
	seen := map[string]bool{}
	for _, model := range page.Models {
		if strings.TrimSpace(model.ID) == "" || seen[model.ID] || model.MaxTokens < 0 {
			return fmt.Errorf("model page contains an empty/duplicate identity or invalid token limit")
		}
		seen[model.ID] = true
	}
	if page.Next != "" && compiled.operations[operation].Models.CursorParameter == "" {
		return fmt.Errorf("model page has a next cursor without declared pagination")
	}
	return nil
}

func verifyModelSamples(ctx context.Context, compiled *Compiled, report *VerificationReport) {
	if len(compiled.modelMappings) == 0 {
		return
	}
	terminal, continuation, encoded := map[string]bool{}, map[string]bool{}, map[string]bool{}
	samplesPath, operationsPath := "/modelSamples/", "/operations/"
	operationSuffix := "/models"

	samplesPath, operationsPath = "/mapping/modelSamples/", "/mapping/operations/"
	operationSuffix = "/decodeModels"

	for _, sample := range compiled.verificationModelSamples() {
		if sample.Direction == EncodeResponse {
			output, err := compiled.previewModelEncoding(ctx, sample.Operation, sample.Input)
			if err == nil && !equalValues(output, sample.Expected) {
				err = fmt.Errorf("model sample differs from expected client catalog")
			}
			report.Checks = append(report.Checks, VerificationCheck{SampleID: sample.ID, Passed: err == nil})
			if err != nil {
				report.Issues = append(report.Issues, verificationIssue(compiled, EncodeResponse, samplesPath+sample.ID, VerificationMismatch, err.Error(), sample.ID))
			} else {
				encoded[sample.Operation] = true
			}
			continue
		}
		page, err := compiled.DecodeModelPage(ctx, sample.Operation, sample.Input)
		if err == nil {
			actual, encodeErr := EncodeValue(page)
			err = encodeErr
			if err == nil && !equalValues(actual, sample.Expected) {
				err = fmt.Errorf("model sample differs from expected catalog page")
			}
		}
		report.Checks = append(report.Checks, VerificationCheck{SampleID: sample.ID, Passed: err == nil})
		if err != nil {
			report.Issues = append(report.Issues, verificationIssue(compiled, "", samplesPath+sample.ID, VerificationMismatch, err.Error(), sample.ID))
			continue
		}
		terminal[sample.Operation] = terminal[sample.Operation] || page.Next == ""
		continuation[sample.Operation] = continuation[sample.Operation] || page.Next != ""
	}
	for _, name := range sortedKeys(compiled.modelMappings) {
		if !terminal[name] || (compiled.operations[name].Models.CursorParameter != "" && !continuation[name]) {
			report.Issues = append(report.Issues, verificationIssue(compiled, "", operationsPath+name+operationSuffix, IncompleteCoverage, "discovery requires terminal and, when paginated, continuation page evidence", ""))
		}
	}
	for _, name := range sortedKeys(compiled.modelEncoders) {
		if !encoded[name] {
			report.Issues = append(report.Issues, verificationIssue(compiled, EncodeResponse, operationsPath+name+"/encodeModels", IncompleteCoverage, "client catalog requires encode_response model evidence", ""))
		}
	}
}

func (compiled *Compiled) previewModelEncoding(ctx context.Context, operation string, input Value) (Value, error) {
	if _, exists := compiled.modelEncoders[operation]; !exists {
		return Value{}, operationMetadataError("/operations/"+escapePointer(operation), "operation has no declared client catalog encoder")
	}
	if err := compiled.modelPageValidator.validate(input, "/models", compiled.limits); err != nil {
		return Value{}, err
	}
	var page ModelPage
	if err := decodeContract(input.Bytes(), &page); err != nil {
		return Value{}, err
	}
	return compiled.EncodeModelPage(ctx, operation, page)
}

// --- operation_input.go ---

func (compiled *Compiled) CheckOperationInput(ctx context.Context, name string, body []byte) error {
	validator, err := compiled.operationInputSchema(ctx, name)
	if err != nil || validator == nil {
		return err
	}
	value, err := ParseValue(body)
	if err == nil {
		err = validateOperationInput(ctx, validator, value, compiled.RequestLimits(ctx), nil)
	}
	return compiled.runtimeError(DecodeRequest, err)
}

// CheckOperationValueInput reuses syntax validation/ownership only. The pinned
// operation schema and the current request budget are evaluated on every call.
func (compiled *Compiled) CheckOperationValueInput(ctx context.Context, name string, value Value) error {
	return compiled.CheckScopedOperationValueInput(ctx, name, value, EvaluationContext{})
}

// CheckScopedOperationValueInput reuses an exact successful operation check in
// the same display-independent wire validation scope, never another schema.
func (compiled *Compiled) CheckScopedOperationValueInput(ctx context.Context, name string, value Value, options EvaluationContext) error {
	validator, err := compiled.operationInputSchema(ctx, name)
	if err != nil || validator == nil {
		return err
	}
	if value.IsZero() {
		return compiled.runtimeError(DecodeRequest, fmt.Errorf("invalid JSON value"))
	}
	limits := compiled.RequestLimits(ctx)
	scope := options.wireValidation
	if scope == nil {
		return compiled.runtimeError(DecodeRequest, validateOperationInput(ctx, validator, value, limits, options.inputView))
	}
	key := wireValidationReceipt{compiled: compiled, operation: name, span: spanIdentity(value.raw), limits: limits}
	scope.mu.Lock()
	valid := scope.operation == key
	scope.mu.Unlock()
	if valid {
		return ctx.Err()
	}
	if err := validateOperationInputScoped(ctx, validator, value, limits, options.inputView, scope); err != nil {
		return compiled.runtimeError(DecodeRequest, err)
	}
	scope.mu.Lock()
	scope.operation = key
	scope.mu.Unlock()
	return nil
}

func validateOperationInput(ctx context.Context, schema *wireSchemaPlan, wire Value, limits Limits, view *inputView) error {
	return validateOperationInputScoped(ctx, schema, wire, limits, view, nil)
}

func validateOperationInputScoped(ctx context.Context, schema *wireSchemaPlan, wire Value, limits Limits, view *inputView, scope *wireValidationScope) error {
	if !view.owns(wire) {
		view = newInputView(wire)
	}
	knownUTF8 := false
	if scope != nil {
		if checked, validUTF8, scopedView := scope.hasRootProof(spanIdentity(wire.raw), limits); checked {
			if scopedView != nil && scopedView.owns(wire) {
				view = scopedView
			} else if !view.hasRootCheck {
				view.rootLimits, view.hasRootCheck = limits, true
			}
			knownUTF8 = validUTF8
		}
	}
	if err := view.checkResources(ctx, wire, limits, "wire"); err != nil {
		return err
	}
	if knownUTF8 || utf8.ValidString(wire.raw) {
		if view.checkedShape == schema && view.shapeLimits == limits {
			return ctx.Err()
		}
		traversal := wireSchemaTraversal{ctx: ctx, numbersVerified: knownUTF8}
		valid, err := schema.acceptsValue(&traversal, wire, &view.borrowed, view.objectReader())
		if err != nil {
			return err
		}
		if valid {
			return ctx.Err()
		}
	}
	return schema.diagnostic.validate(wire, "/operation/input", limits)
}

func (compiled *Compiled) operationInputSchema(ctx context.Context, name string) (*wireSchemaPlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, exists := compiled.operations[name]; !exists {
		return nil, compiled.runtimeError(DecodeRequest, fmt.Errorf("unknown operation %q", name))
	}
	return compiled.operationSchemas[name], nil
}

// --- operation_metadata.go ---

type operationMetadata struct {
	id, startedAt Value
}

// WithOperation binds one gateway-owned execution identity and its Unix start
// time. Reuse the returned context for every frame and finalization in this
// execution; expressions cannot replace these facts through context Values.
func (options EvaluationContext) WithOperation(id string, startedAt int64) (EvaluationContext, error) {
	if id == "" {
		return options, operationMetadataError("/operation/id", "operation identity must not be empty")
	}
	if startedAt < 0 {
		return options, operationMetadataError("/operation/startedAt", "operation start time must be nonnegative Unix seconds")
	}
	options.operation = &operationMetadata{id: StringValue(id), startedAt: coreInteger(startedAt)}
	return options, nil
}

// WithOperation shares the execution facts already bound to options with the
// conversion route. Runtime reads use these facts, never user context fields.
func (route ConversionContext) WithOperation(options EvaluationContext) ConversionContext {
	route.operation = options.operation
	return route
}

func operationMetadataError(path, reason string) error {
	return &ConversionError{Issues: []ConversionIssue{{Code: InvalidInput, Severity: SeverityError, Stage: "runtime", Path: path, Reason: reason}}}
}

// --- request_clone.go ---

func (request *Request) Clone() *Request {
	if request == nil {
		return nil
	}
	copy := *request
	copy.Parameters = maps.Clone(request.Parameters)
	if request.Reasoning != nil {
		value := *request.Reasoning
		copy.Reasoning = &value
	}
	copy.ClientOutput = cloneClientOutput(request.ClientOutput)
	copy.Cache = append([]CacheIntent(nil), request.Cache...)
	copy.Resources = append([]Resource(nil), request.Resources...)
	copy.Content = cloneNodes(request.Content)
	if request.Tools != nil {
		copy.Tools = make([]Tool, len(request.Tools))
		for index, tool := range request.Tools {
			copy.Tools[index] = tool
			copy.Tools[index].Cache = append([]CacheIntent(nil), tool.Cache...)
			copy.Tools[index].Options = maps.Clone(tool.Options)
		}
	}
	return &copy
}

func cloneClientOutput(output *ClientOutput) *ClientOutput {
	if output == nil {
		return nil
	}
	copy := *output
	if output.IncludeUsage != nil {
		value := *output.IncludeUsage
		copy.IncludeUsage = &value
	}
	if output.ResponsesStorage != nil {
		value := *output.ResponsesStorage
		copy.ResponsesStorage = &value
	}
	return &copy
}

func cloneNodes(nodes []Node) []Node {
	if nodes == nil {
		return nil
	}
	copy := make([]Node, len(nodes))
	for index, node := range nodes {
		copy[index] = node
		copy[index].Metadata = append([]ResponseMetadata(nil), node.Metadata...)
		copy[index].Attributes = maps.Clone(node.Attributes)
		if node.Input != nil {
			input := *node.Input
			copy[index].Input = &input
		}
		copy[index].Cache = append([]CacheIntent(nil), node.Cache...)
		copy[index].Resources = append([]Resource(nil), node.Resources...)
		copy[index].Children = cloneNodes(node.Children)
		copy[index].ReasoningContent = cloneNodes(node.ReasoningContent)
	}
	return copy
}

// --- request_output_validation.go ---

func (compiled *Compiled) ValidateRequestOutput(ctx context.Context, wire Value, options EvaluationContext) error {
	ctx = options.withWireValidationContext(ctx)
	limits := compiled.RequestLimits(ctx)
	mapping := compiled.mappings[EncodeRequest]
	check := mapping.finalCheck
	// Zero-allocation fast path when scopedWireValidation already holds both
	// root and spec proofs (e.g. from strict native encoder/splicer).
	proved := false
	if scope := scopedWireValidation(ctx); scope != nil {
		span := spanIdentity(wire.raw)
		if validator, ok := compiled.selectFinalWireContract(EncodeRequest).contextValidator.(*specWireValidator); ok {
			key := wireValidationReceipt{compiled: compiled, span: span, direction: EncodeRequest, limits: limits, validator: validator}
			scope.mu.Lock()
			proved = scope.rootChecked && scope.rootSpan == span && scope.rootLimits == limits && scope.spec == key
			scope.mu.Unlock()
			if proved {
				if !check.isBound() {
					return nil
				}
				canSkipCheck := false
				if mapping.finalCheckEmptyOK {
					if options.ClientOutput == nil {
						canSkipCheck = true
					} else if mapping.finalCheckOnlyStorage {
						rs := options.ClientOutput.ResponsesStorage
						if rs == nil {
							canSkipCheck = true
						} else if !rs.Requested && !rs.Effective && !rs.RequestedUnknown && !rs.EffectiveUnknown &&
							rs.Raw.IsZero() && slices.Contains(mapping.finalCheckDefaultStorageCodecs, rs.SourceCodec) {
							canSkipCheck = true
						}
					}
				}
				if canSkipCheck && !hasUnicodeEscape(wire.raw) {
					absent := true
					for _, k := range mapping.finalCheckWireKeys {
						if FastContainsJSONKey(wire.raw, k) {
							absent = false
							break
						}
					}
					if absent {
						return nil
					}
				}
			}
		}
	}
	options = options.withInputView(wire)
	view := options.inputView
	if !proved {
		if !view.hasRootCheck {
			if checked, _, scopedView := scopedWireValidation(ctx).hasRootProof(spanIdentity(wire.raw), limits); checked {
				if scopedView != nil && scopedView.owns(wire) {
					view = scopedView
					options.inputView = view
				} else {
					view.rootLimits, view.hasRootCheck = limits, true
				}
			}
		}
		if err := view.checkResources(ctx, wire, limits, "request_wire"); err != nil {
			return resourceIssue(err, compiled.identity, EncodeRequest, "encode.request")
		}
		if err := compiled.validateWireInputView(ctx, EncodeRequest, view, limits, compiled.selectFinalWireContract(EncodeRequest)); err != nil {
			return err
		}
	}
	if !check.isBound() {
		return nil
	}
	state := evaluation{ctx: ctx, input: wire, root: wire, inputView: view, valueReader: &view.borrowed, objectReader: view.objectReader(),
		runtime: evaluationRuntime{isBound: true, clientOutput: options.ClientOutput}, budget: &evaluationBudget{limits: limits, stepLimit: compiled.limits.Nodes}}
	state.observeDocument(ctx, EncodeRequest)
	value, err := check.evaluate(state)
	if err != nil {
		return compiled.mappingError(EncodeRequest, err)
	}
	isValid, err := readBoolean(value)
	if err == nil && !isValid {
		err = fmt.Errorf("final request does not satisfy its declared caller-intent check")
	}
	if err != nil {
		return compiled.mappingError(EncodeRequest, locateMappingError(check.path(), err))
	}
	return nil
}

// --- request_verdict.go ---

type requestVerdict struct {
	snapshot *Request
	target   Target
	limits   Limits
}

func retainRequestVerdict(request *Request, target Target, limits Limits) {
	snapshot := cloneRequestSemantic(request)
	snapshot.verdict = nil
	target.Capabilities = maps.Clone(target.Capabilities)
	request.verdict = &requestVerdict{snapshot: snapshot, target: target, limits: limits}
}

func requestContextUnchanged(request *Request) bool {
	return request != nil && request.verdict != nil && equalRequestValidationInputs(request, request.verdict.snapshot)
}

func requestCheckUnchanged(request *Request, target Target, limits Limits) bool {
	if request == nil || request.verdict == nil {
		return false
	}
	verdict := request.verdict
	return verdict.limits == limits && verdict.target.Protocol == target.Protocol &&
		verdict.target.Direction == target.Direction && verdict.target.Scope == target.Scope &&
		maps.Equal(verdict.target.Capabilities, target.Capabilities) && equalRequestValidationInputs(request, verdict.snapshot)
}

var (
	requestFieldComparators  = buildRequestFieldComparators()
	responseFieldComparators = buildResponseFieldComparators()
	requestContentBit        uint64
	responseOwnerBits        uint64
)

type requestFieldComparator struct {
	bit            uint64
	isClientOutput bool
	equal          func(left, right *Request) bool
}

type responseFieldComparator struct {
	bit      uint64
	isNative bool
	equal    func(left, right *Response) bool
}

func buildRequestFieldComparators() []requestFieldComparator {
	requestType := reflect.TypeFor[Request]()
	fields := typedLimitPlans[requestType].fields
	out := make([]requestFieldComparator, 0, len(fields))
	for _, field := range fields {
		bit := uint64(1) << field.index
		name := requestType.Field(field.index).Name
		var eq func(left, right *Request) bool
		switch name {
		case "SchemaVersion":
			eq = func(a, b *Request) bool { return a.SchemaVersion == b.SchemaVersion }
		case "Source":
			eq = func(a, b *Request) bool { return a.Source == b.Source }
		case "Model":
			eq = func(a, b *Request) bool { return a.Model.raw == b.Model.raw }
		case "Content":
			requestContentBit = bit
			eq = func(a, b *Request) bool { return equalCoreNodes(a.Content, b.Content) }
		case "Tools":
			eq = func(a, b *Request) bool { return equalCoreTools(a.Tools, b.Tools) }
		case "ToolChoice":
			eq = func(a, b *Request) bool { return a.ToolChoice.raw == b.ToolChoice.raw }
		case "Parameters":
			eq = func(a, b *Request) bool { return equalCoreObject(a.Parameters, b.Parameters) }
		case "OutputLimitDefault":
			eq = func(a, b *Request) bool { return a.OutputLimitDefault == b.OutputLimitDefault }
		case "Reasoning":
			eq = func(a, b *Request) bool { return equalCoreReasoning(a.Reasoning, b.Reasoning) }
		case "Cache":
			eq = func(a, b *Request) bool { return equalCoreCacheIntents(a.Cache, b.Cache) }
		case "Resources":
			eq = func(a, b *Request) bool { return equalCoreResources(a.Resources, b.Resources) }
		case "Native":
			eq = func(a, b *Request) bool { return equalCoreNative(a.Native, b.Native) }
		case "ClientOutput":
			eq = func(a, b *Request) bool { return equalCoreClientOutput(a.ClientOutput, b.ClientOutput) }
		default:
			idx, plan := field.index, field.plan
			eq = func(a, b *Request) bool {
				return equalCoreSnapshot(reflect.ValueOf(a).Elem().Field(idx), reflect.ValueOf(b).Elem().Field(idx), plan)
			}
		}
		out = append(out, requestFieldComparator{bit: bit, isClientOutput: name == "ClientOutput", equal: eq})
	}
	return out
}

func buildResponseFieldComparators() []responseFieldComparator {
	responseType := reflect.TypeFor[Response]()
	fields := typedLimitPlans[responseType].fields
	out := make([]responseFieldComparator, 0, len(fields))
	for _, field := range fields {
		bit := uint64(1) << field.index
		name := responseType.Field(field.index).Name
		var eq func(left, right *Response) bool
		switch name {
		case "Metadata":
			responseOwnerBits |= bit
			eq = func(a, b *Response) bool { return equalCoreMetadata(a.Metadata, b.Metadata) }
		case "SchemaVersion":
			eq = func(a, b *Response) bool { return a.SchemaVersion == b.SchemaVersion }
		case "Source":
			eq = func(a, b *Response) bool { return a.Source == b.Source }
		case "ID":
			eq = func(a, b *Response) bool { return a.ID.raw == b.ID.raw }
		case "Model":
			eq = func(a, b *Response) bool { return a.Model.raw == b.Model.raw }
		case "Status":
			eq = func(a, b *Response) bool { return a.Status.raw == b.Status.raw }
		case "Content":
			responseOwnerBits |= bit
			eq = func(a, b *Response) bool { return equalCoreNodes(a.Content, b.Content) }
		case "Usage":
			eq = func(a, b *Response) bool { return equalCoreUsage(a.Usage, b.Usage) }
		case "Error":
			eq = func(a, b *Response) bool { return a.Error.raw == b.Error.raw }
		case "Attributes":
			eq = func(a, b *Response) bool { return equalCoreObject(a.Attributes, b.Attributes) }
		case "Native":
			eq = func(a, b *Response) bool { return equalCoreNative(a.Native, b.Native) }
		default:
			idx, plan := field.index, field.plan
			eq = func(a, b *Response) bool {
				return equalCoreSnapshot(reflect.ValueOf(a).Elem().Field(idx), reflect.ValueOf(b).Elem().Field(idx), plan)
			}
		}
		out = append(out, responseFieldComparator{bit: bit, isNative: name == "Native", equal: eq})
	}
	return out
}

func equalCoreObject(left, right Object) bool {
	if (left == nil) != (right == nil) || len(left) != len(right) {
		return false
	}
	for k, lv := range left {
		rv, ok := right[k]
		if !ok || lv.raw != rv.raw {
			return false
		}
	}
	return true
}

func equalCoreNative(left, right *Native) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Source != right.Source || left.Value.raw != right.Value.raw {
		return false
	}
	if left.RequestContext == nil || right.RequestContext == nil {
		return left.RequestContext == right.RequestContext
	}
	return left.RequestContext.Scope == right.RequestContext.Scope &&
		left.RequestContext.InterleavedThinking == right.RequestContext.InterleavedThinking &&
		equalCoreObject(left.RequestContext.Values, right.RequestContext.Values)
}

func equalCoreResources(left, right []Resource) bool {
	if (left == nil) != (right == nil) || len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].Kind != right[i].Kind || left[i].ID.raw != right[i].ID.raw || left[i].Scope != right[i].Scope {
			return false
		}
	}
	return true
}

func equalCoreCacheIntents(left, right []CacheIntent) bool {
	if (left == nil) != (right == nil) || len(left) != len(right) {
		return false
	}
	for i := range left {
		a, b := &left[i], &right[i]
		if a.Kind != b.Kind || a.Location != b.Location || a.Value.raw != b.Value.raw || a.TTL.raw != b.TTL.raw {
			return false
		}
		if a.Resource == nil || b.Resource == nil {
			if a.Resource != b.Resource {
				return false
			}
		} else if a.Resource.Kind != b.Resource.Kind || a.Resource.ID.raw != b.Resource.ID.raw || a.Resource.Scope != b.Resource.Scope {
			return false
		}
	}
	return true
}

func equalCoreMetadata(left, right []ResponseMetadata) bool {
	if (left == nil) != (right == nil) || len(left) != len(right) {
		return false
	}
	for i := range left {
		a, b := &left[i], &right[i]
		if a.Meaning != b.Meaning || a.References.raw != b.References.raw || a.Name != b.Name ||
			a.Location != b.Location || a.Codec != b.Codec || a.SourceCodec != b.SourceCodec ||
			a.Path != b.Path || a.Value.raw != b.Value.raw || a.Update != b.Update {
			return false
		}
	}
	return true
}

func equalCoreNodes(left, right []Node) bool {
	if (left == nil) != (right == nil) || len(left) != len(right) {
		return false
	}
	for i := range left {
		a, b := &left[i], &right[i]
		if a.rangeAssociation != b.rangeAssociation || a.Kind != b.Kind || a.ReasoningForm != b.ReasoningForm ||
			a.Role.raw != b.Role.raw || a.ID.raw != b.ID.raw || a.CallID.raw != b.CallID.raw ||
			a.Name.raw != b.Name.raw || a.Status.raw != b.Status.raw || a.Payload.raw != b.Payload.raw {
			return false
		}
		if (a.Input == nil) != (b.Input == nil) || (a.Input != nil && (a.Input.Kind != b.Input.Kind || a.Input.Value.raw != b.Input.Value.raw)) {
			return false
		}
		if (a.Source == nil) != (b.Source == nil) || (a.Source != nil && *a.Source != *b.Source) {
			return false
		}
		if !equalCoreMetadata(a.Metadata, b.Metadata) || !equalCoreNodes(a.ReasoningContent, b.ReasoningContent) ||
			!equalCoreNodes(a.Children, b.Children) || !equalCoreCacheIntents(a.Cache, b.Cache) ||
			!equalCoreResources(a.Resources, b.Resources) || !equalCoreObject(a.Attributes, b.Attributes) ||
			!equalCoreNative(a.Native, b.Native) {
			return false
		}
	}
	return true
}

func equalCoreTools(left, right []Tool) bool {
	if (left == nil) != (right == nil) || len(left) != len(right) {
		return false
	}
	for i := range left {
		a, b := &left[i], &right[i]
		if a.Kind != b.Kind || a.Name.raw != b.Name.raw || a.Description.raw != b.Description.raw ||
			a.InputSchema.raw != b.InputSchema.raw || a.Format.raw != b.Format.raw ||
			!equalCoreObject(a.Options, b.Options) || !equalCoreCacheIntents(a.Cache, b.Cache) || !equalCoreNative(a.Native, b.Native) {
			return false
		}
	}
	return true
}

func equalCoreReasoning(left, right *ReasoningIntent) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Mode == right.Mode && left.Effort.raw == right.Effort.raw && left.EffortScope == right.EffortScope &&
		left.Budget.raw == right.Budget.raw && left.Summary.raw == right.Summary.raw &&
		left.Interleaved == right.Interleaved && left.HistoryRetention.raw == right.HistoryRetention.raw
}

func equalCoreClientOutput(left, right *ClientOutput) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.RequireContinuationState != right.RequireContinuationState || left.CollectUsage != right.CollectUsage ||
		left.RawStreamOptions.raw != right.RawStreamOptions.raw {
		return false
	}
	if (left.IncludeUsage == nil) != (right.IncludeUsage == nil) || (left.IncludeUsage != nil && *left.IncludeUsage != *right.IncludeUsage) {
		return false
	}
	if left.ResponsesStorage == nil || right.ResponsesStorage == nil {
		return left.ResponsesStorage == right.ResponsesStorage
	}
	a, b := left.ResponsesStorage, right.ResponsesStorage
	return a.SourceCodec == b.SourceCodec && a.RequestedUnknown == b.RequestedUnknown &&
		a.EffectiveUnknown == b.EffectiveUnknown && a.Raw.raw == b.Raw.raw &&
		a.Requested == b.Requested && a.Effective == b.Effective
}

func equalCoreCounter(left, right *Counter) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func equalCoreUsage(left, right *Usage) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.ExecutionSpeed.raw != right.ExecutionSpeed.raw || left.Executions.raw != right.Executions.raw ||
		left.Attribution.raw != right.Attribution.raw || left.CacheBilling.raw != right.CacheBilling.raw ||
		!equalCoreCounter(left.Input, right.Input) || !equalCoreCounter(left.Output, right.Output) ||
		!equalCoreCounter(left.Total, right.Total) || !equalCoreCounter(left.CacheRead, right.CacheRead) ||
		!equalCoreCounter(left.CacheCreation, right.CacheCreation) {
		return false
	}
	if (left.Details == nil) != (right.Details == nil) || len(left.Details) != len(right.Details) {
		return false
	}
	for k, lv := range left.Details {
		rv, ok := right.Details[k]
		if !ok || lv != rv {
			return false
		}
	}
	return true
}

func equalRequestValidationInputs(left, right *Request) bool {
	// CheckRequest and validateRequestContext never inspect delivery settings.
	// Default conversion edits CollectUsage on every request; that alone cannot
	// invalidate a content verdict. All other exported fields remain compared,
	// even those the validators do not currently read. Replay uses the STRICT
	// comparator below: a mapping can observe any delivery setting.
	if left == nil || right == nil {
		return left == right
	}
	for _, field := range requestFieldComparators {
		if !field.isClientOutput && !field.equal(left, right) {
			return false
		}
	}
	return true
}

func equalRequestSnapshot(left, right *Request) bool {
	if left == nil || right == nil {
		return left == right
	}
	for _, field := range requestFieldComparators {
		if !field.equal(left, right) {
			return false
		}
	}
	return true
}

// Core documents are closed, acyclic typed trees. Unlike DeepEqual this walk
// needs neither a visited-pointer map nor interfaces for scalar fields. It must
// not shortcut equal pointers: public mutable containers may alias a witness's
// private metadata, but only Values themselves are immutable. Unexported fields
// are execution receipts, not semantic input; Value.raw and Node's protected
// range association are compared explicitly. Replay checks continuation state
// separately and always rechecks native authorization/provenance.
func equalCoreSnapshot(left, right reflect.Value, plan *typedPlan) bool {
	if plan == nil || !plan.isSupported {
		return false
	}
	if plan.isJSON {
		return left.Field(0).String() == right.Field(0).String()
	}
	switch left.Kind() {
	case reflect.Pointer:
		if left.IsNil() || right.IsNil() {
			return left.IsNil() == right.IsNil()
		}
		return equalCoreSnapshot(left.Elem(), right.Elem(), plan.element)
	case reflect.Struct:
		if left.Type() == reflect.TypeFor[Node]() && left.Field(0).String() != right.Field(0).String() {
			return false
		}
		for _, field := range plan.fields {
			if !equalCoreSnapshot(left.Field(field.index), right.Field(field.index), field.plan) {
				return false
			}
		}
		return true
	case reflect.Slice:
		if left.IsNil() != right.IsNil() || left.Len() != right.Len() {
			return false
		}
		for index := range left.Len() {
			if !equalCoreSnapshot(left.Index(index), right.Index(index), plan.element) {
				return false
			}
		}
		return true
	case reflect.Map:
		if left.IsNil() != right.IsNil() || left.Len() != right.Len() {
			return false
		}
		iterator := left.MapRange()
		for iterator.Next() {
			other := right.MapIndex(iterator.Key())
			if !other.IsValid() || !equalCoreSnapshot(iterator.Value(), other, plan.element) {
				return false
			}
		}
		return true
	case reflect.String:
		return left.String() == right.String()
	case reflect.Bool:
		return left.Bool() == right.Bool()
	case reflect.Int, reflect.Int64:
		return left.Int() == right.Int()
	default:
		// A newly introduced type cannot silently gain a cached validation pass.
		return false
	}
}

// --- request_workspace.go ---

type requestEncodingWorkspace struct {
	compiled     *Compiled
	identity     Identity
	source       Provenance
	context      NativeRequestContext
	limits       Limits
	original     Value
	baseline     *Request
	finished     *Request // Immutable successful decode; absent when authorization could edit it.
	continuation *continuationInput
	runtime      *evaluationRuntime
}

// requestReplay belongs to one synchronous encode, including its baseline
// encoding. It never attaches reconstructed state to the caller's Native.
type requestReplay struct {
	compiled *Compiled
	options  EvaluationContext
	current  *Request
	prepared preparedRequestReplay
}

type preparedRequestReplay struct {
	compiled *Compiled
	original Value
	baseline *Request
	options  EvaluationContext
}

func newRequestReplay(compiled *Compiled, options EvaluationContext) *requestReplay {
	options.requestReplay = nil
	return &requestReplay{compiled: compiled, options: options}
}

func (replay *requestReplay) canReuseOutput(ctx context.Context) bool {
	prepared := replay.prepared
	// Equal semantic input is insufficient for stateful or delivery-observing
	// programs. They retain their independent baseline execution even when the
	// ordinary request document happens to match byte for byte.
	if !replay.compiled.mappings[EncodeRequest].canReuseRequestOutput ||
		replay.options.State != nil || replay.options.packageTransaction != nil || replay.options.outputStream != nil {
		return false
	}
	if prepared.baseline == nil || replay.current == nil || replay.current.continuationInput != nil || prepared.baseline.continuationInput != nil ||
		replay.current.continuationsAccepted != prepared.baseline.continuationsAccepted ||
		prepared.options.Scope != replay.options.Scope || prepared.options.InterleavedThinking != replay.options.InterleavedThinking ||
		!maps.Equal(prepared.options.Values, replay.options.Values) {
		return false
	}
	leftInput, leftOutput, leftWork := replay.compiled.mappingLimits(ctx, EncodeRequest)
	rightInput, rightOutput, rightWork := prepared.compiled.mappingLimits(ctx, EncodeRequest)
	return leftInput == rightInput && leftOutput == rightOutput && leftWork == rightWork &&
		replay.compiled.wireLimits(ctx, EncodeRequest) == prepared.compiled.wireLimits(ctx, EncodeRequest) &&
		equalRequestSnapshot(replay.current, prepared.baseline)
}

func (replay *requestReplay) load(ctx context.Context, native *Native) (preparedRequestReplay, error) {
	if replay.prepared.baseline != nil {
		return replay.prepared, nil
	}
	prepared, err := replay.compiled.prepareRequestReplay(ctx, native, replay.options)
	if err != nil {
		return preparedRequestReplay{}, err
	}
	replay.prepared = prepared
	return prepared, nil
}

func (compiled *Compiled) prepareRequestReplay(ctx context.Context, native *Native, options EvaluationContext) (preparedRequestReplay, error) {
	// Replay must not repeat routing/authorization. Validate against the selected
	// target before restoring the source decoder's independent context.
	options.ResolveRequestScope = nil
	snapshotLimits := requestLimits(ctx, DefaultLimits(), false)
	original, err := ReplayNative(*native, compiled.target(EncodeRequest, options), nil, snapshotLimits)
	if err != nil {
		return preparedRequestReplay{}, err
	}
	replay := *compiled
	replay.limits, replay.explicitLimits = snapshotLimits, true
	request := compiled.requestReplayBaseline(native, snapshotLimits)
	if source := native.RequestContext; source != nil {
		options.Scope, options.Values, options.InterleavedThinking = source.Scope, maps.Clone(source.Values), source.InterleavedThinking
	}
	if request != nil && (!options.canReuseRequestDecode() || !native.requestWorkspace.matchesRuntime(compiled, options)) {
		request = nil
	}
	if request != nil && native.requestWorkspace.finished != nil &&
		native.requestWorkspace.finished.Native.Source == native.Source &&
		compiled.nativeLimits(ctx, EncodeRequest) == replay.nativeLimits(ctx, EncodeRequest) {
		// The workspace owns this exact successful decode, under identical
		// immutable wire/source/context/limits. No callback or candidate has ever
		// owned it. Reuse it read-only rather than finishing a fresh clone.
		request = native.requestWorkspace.finished
		err = replay.runtimeError(DecodeRequest, ctx.Err())
	} else if request == nil {
		request, err = replay.decodeRequestValue(ctx, original, options, &native.Source.Scope)
	} else {
		decoded := request
		if err = ctx.Err(); err == nil {
			request, err = replay.finishDecodedRequest(ctx, original, cloneRequestSemantic(request), options, &native.Source.Scope)
		}
		if err == nil {
			replay.attachRequestWorkspace(ctx, request, decoded, options)
		}
		err = replay.runtimeError(DecodeRequest, err)
	}
	if err != nil {
		return preparedRequestReplay{}, err
	}
	selection := request.continuationInput
	if selection != nil {
		if options.continuationInput == nil || options.continuationInput.input != selection.input || options.continuationInput.compiled != compiled {
			return preparedRequestReplay{}, operationMetadataError("/continuation", "native carrier replay lacks the authenticated source revision")
		}
		original, err = selection.strip(ctx, original, "", snapshotLimits)
		if err != nil {
			return preparedRequestReplay{}, err
		}
		options.continuationInput = selection
	}
	options.Scope = native.Source.Scope
	return preparedRequestReplay{compiled: &replay, original: original, baseline: request, options: options}, nil
}

func (compiled *Compiled) supportsRequestWorkspace() bool {
	return compiled.mappings[DecodeRequest].hasCoreOutputPlan && compiled.mappings[EncodeRequest].hasCoreInputPlan
}

func (compiled *Compiled) attachRequestWorkspace(ctx context.Context, request, baseline *Request, options EvaluationContext) {
	native := request.Native
	if native == nil || !compiled.supportsRequestWorkspace() {
		return
	}
	sourceContext := *native.RequestContext
	sourceContext.Values = maps.Clone(sourceContext.Values)
	native.requestWorkspace = &requestEncodingWorkspace{
		compiled: compiled,
		identity: compiled.identity, source: native.Source, context: sourceContext,
		limits: compiled.wireLimits(ctx, DecodeRequest), original: native.Value, baseline: baseline,
		continuation: request.continuationInput,
	}
	if compiled.mappings[DecodeRequest].requestRuntimeReads != 0 {
		runtime := bindEvaluationRuntime(compiled, DecodeRequest, options)
		runtime.clientOutput = cloneCoreClientOutputPointer(runtime.clientOutput)
		native.requestWorkspace.runtime = &runtime
	}
}

func (options EvaluationContext) canReuseRequestDecode() bool {
	return options.packageTransaction == nil && options.outputStream == nil && options.continuation == nil
}

func (workspace *requestEncodingWorkspace) matchesRuntime(compiled *Compiled, options EvaluationContext) bool {
	mask := compiled.mappings[DecodeRequest].requestRuntimeReads
	if workspace.runtime == nil {
		return mask == 0
	}
	current := bindEvaluationRuntime(compiled, DecodeRequest, options)
	decoded := *workspace.runtime
	if mask&(runtimeReadsClientOutput|runtimeReadsOther) != 0 && !reflect.DeepEqual(current.clientOutput, decoded.clientOutput) ||
		mask&(runtimeReadsOperation|runtimeReadsOther) != 0 && !reflect.DeepEqual(current.operation, decoded.operation) ||
		mask&runtimeReadsThinking != 0 && current.isInterleavedThinking != decoded.isInterleavedThinking ||
		mask&runtimeReadsScope != 0 && current.scopeModel != decoded.scopeModel {
		return false
	}
	current.clientOutput, decoded.clientOutput = nil, nil
	current.operation, decoded.operation = nil, nil
	return mask&runtimeReadsOther == 0 || current == decoded
}

func (compiled *Compiled) requestReplayBaseline(native *Native, limits Limits) *Request {
	workspace := native.requestWorkspace
	if workspace == nil || workspace.compiled != compiled || !compiled.supportsRequestWorkspace() || workspace.identity != compiled.identity || workspace.source != native.Source || spanIdentity(workspace.original.raw) != spanIdentity(native.Value.raw) || workspace.limits != limits {
		return nil
	}
	source := native.RequestContext
	if source == nil || source.Scope != workspace.context.Scope || source.InterleavedThinking != workspace.context.InterleavedThinking || !maps.Equal(source.Values, workspace.context.Values) {
		return nil
	}

	return workspace.baseline
}

func cloneRequestSemantic(request *Request) *Request {
	return cloneCoreRequestPointer(request)
}

// --- response_collector.go ---

type collectedPosition struct {
	continuation *continuationEntity
	parent       string
	collection   string
	index        int
}

// ResponseCollector assembles a bounded result for consumers that need a whole
// response (Agent and probes). Ordinary gateway streams use EventReplay alone.
type ResponseCollector struct {
	retention streamReservation
	replay    *EventReplay
	response  Response
	items     map[string]collectedPosition
	// Auxiliary native frames cannot establish an identity or borrow one from
	// an unrelated later event; bind them to the observed response start.
	startedResponseID Value
	// Prefix entries become immutable once preceding messages close. Advancing
	// this frontier visits each top-level item once across the whole stream.
	topKeys                      []string
	ordinals                     []int
	containers                   bool
	hasServerTools               bool
	texts                        map[string]*collectedText
	metadata                     map[string]int
	metadataDeltas               map[string][]*collectedMetadata
	metadataItems, metadataBytes int
	unmapped                     []Value
	unmappedBytes                int
	headerBaseBytes              int
	headerBytes, snapshotItems   int
	proofBytes                   int
	usageBytes, usageItems       int
	failure                      error
	hasResult                    bool
	isReleased                   bool
	bytes                        int
	limit                        int
}

type collectedText struct {
	strings.Builder
	dirty bool
}

// Text is encoded only at an observation boundary, never after every delta.
// Replay still validates every delta/snapshot before it reaches this owner.
func (collector *ResponseCollector) materializeText(key string) {
	text := collector.texts[key]
	if text != nil && text.dirty {
		item := collector.item(key)
		if item.Kind == ServerToolNode {
			item.Input.Value = StringValue(text.String())
		} else {
			item.Payload = StringValue(text.String())
		}
		text.dirty = false
	}
}

func (collector *ResponseCollector) materializeTexts() {
	for key := range collector.texts {
		collector.materializeText(key)
	}
}

// CompletedNode returns an isolated snapshot only at an acknowledged item end.
// Retaining its continuation proof can fail the shared budget; that failure is
// distinct from a node whose final ordinal is not yet known.
func (collector *ResponseCollector) CompletedNode(event Event) (Node, int, bool, error) {
	return collector.completedNode(event.itemInput())
}

func (collector *ResponseCollector) completedNode(event streamItemInput) (Node, int, bool, error) {
	if collector.failure != nil {
		return Node{}, 0, false, collector.failure
	}
	if event.Type != ItemFinished {
		return Node{}, 0, false, nil
	}
	key, err := event.key(collector.replay.identities)
	if err != nil {
		return Node{}, 0, false, nil
	}
	position, ok := collector.items[key]
	if !ok || position.collection != "" {
		return Node{}, 0, false, nil
	}
	node := collector.item(key)
	if node.Kind == MessageNode {
		return Node{}, 0, false, nil
	}
	top := position.index
	if position.parent != "" {
		top = collector.items[position.parent].index
	}
	// A preceding open message could still append children and shift this
	// ordinal. Such nodes are captured from the complete terminal response.
	if len(collector.ordinals) == 0 {
		collector.ordinals = append(collector.ordinals, 0)
	}
	for len(collector.ordinals) <= top {
		index := len(collector.ordinals) - 1
		previous := collector.replay.items[collector.topKeys[index]]
		if previous != nil && previous.kind == MessageNode && !previous.isFinished {
			return Node{}, 0, false, nil
		}
		n := collector.response.Content[index]
		count := 1
		if n.Kind == MessageNode {
			count = len(n.Children)
		}
		collector.ordinals = append(collector.ordinals, collector.ordinals[index]+count)
	}
	ordinal := collector.ordinals[top]
	if position.parent != "" {
		ordinal += position.index
	}
	collector.materializeText(key)
	collector.materializeItemMetadata(key)
	if position.continuation != nil {
		if err := collector.completeContinuation(position.continuation, *node); err != nil {
			return Node{}, 0, false, err
		}
	}
	if node.Kind == ServerToolNode {
		return cloneServerTool(node), ordinal, true, nil
	}
	return CanonicalReasoning(cloneNodes([]Node{*node})[0]), ordinal, true, nil
}

func (collector *ResponseCollector) item(key string) *Node {
	p := collector.items[key]
	if p.parent != "" {
		parent := collector.item(p.parent)
		if p.collection == "reasoning_content" {
			return &parent.ReasoningContent[p.index]
		}
		return &parent.Children[p.index]
	}
	return &collector.response.Content[p.index]
}

// NewResponseCollector uses the same lifecycle validator as live forwarding.
func NewResponseCollector(target Target, limits Limits) (*ResponseCollector, error) {
	replay, err := NewEventReplay(target, limits)
	if err != nil {
		return nil, err
	}
	response := Response{SchemaVersion: ProtocolCoreVersion, Source: target.Protocol}
	base, err := measureSemanticValue(&response, semanticLimits(limits))
	if err != nil {
		return nil, err
	}
	return &ResponseCollector{replay: replay, response: response, items: map[string]collectedPosition{}, texts: map[string]*collectedText{}, metadata: map[string]int{}, limit: limits.BufferBytes, headerBaseBytes: base.bytes}, nil
}

// Consume returns the newly appended text, if any. Snapshot prefixes and
// duplicate sequence frames never appear twice in a caller's output.
func (collector *ResponseCollector) Consume(event Event) (kind NodeKind, delta string, err error) {
	if collector.isReleased {
		return "", "", streamIssue(InvalidAssociation, "/state", "released response collector cannot resume")
	}
	if collector.failure != nil {
		return "", "", collector.failure
	}
	isAccepted, err := collector.replay.Consume(event)
	if err != nil || !isAccepted {
		return "", "", err
	}
	return collector.collectAccepted(collectedEventInput{streamItemInput: event.itemInput(), Response: event.Response, ResponseID: event.ResponseID, Unmapped: event.Unmapped, hasControl: event.controlReceipt != nil, isAuxiliary: event.auxiliary != nil})
}

type collectedEventInput struct {
	streamItemInput
	Response                *Response
	ResponseID              Value
	Unmapped                *Native
	hasControl, isAuxiliary bool
}

func (collector *ResponseCollector) collectAccepted(event collectedEventInput) (kind NodeKind, delta string, err error) {
	defer func() {
		if err == nil {
			err = collector.checkRetention()
			if err != nil {
				kind, delta = "", ""
			}
		}
		if err != nil {
			collector.failure = err
			collector.materializeTexts()
			collector.materializeMetadata()
			clear(collector.texts)
			collector.replay.releaseToolInputs()
			collector.replay.retention.commit(collector.replay.retainedItems(), collector.replay.retainedBytes())
		}
	}()
	if event.Unmapped != nil {
		if err := collector.collectUnmapped(event.Unmapped); err != nil {
			return "", "", err
		}
	}
	if event.hasControl {
		return "", "", nil
	}
	if event.isAuxiliary {
		if collector.startedResponseID.IsZero() || !equalValues(collector.startedResponseID, event.ResponseID) {
			return "", "", streamIssue(InvalidAssociation, "/responseId", "auxiliary event requires the identity of an earlier response start")
		}
		return "", "", nil
	}
	header := collector.response
	metadata, hasMetadata := mergeCollectedMetadata(header.Metadata, event.Metadata)
	hasIdentity := !event.ResponseID.IsZero() && event.ResponseID != header.ID
	if hasMetadata || hasIdentity {
		header.Metadata = metadata
		if hasIdentity {
			header.ID = event.ResponseID
		}
		if err := collector.setResponse(header, false); err != nil {
			return "", "", err
		}
	}
	if event.Response != nil {
		if err := CheckGenerationOutcome(event.Response); err != nil {
			return "", "", err
		}
	}
	switch event.Type {
	case ResponseStarted:
		collector.startedResponseID = event.ResponseID
		if event.Response != nil {
			collector.materializeMetadata()
			id, metadata := collector.response.ID, collector.response.Metadata
			snapshot := *event.Response
			if snapshot.ID.IsZero() {
				snapshot.ID = id
			}
			snapshot.Metadata, _ = mergeCollectedMetadata(metadata, event.Response.Metadata)
			if err := collector.setResponse(snapshot, true); err != nil {
				return "", "", err
			}
			collector.ownServerResponseContent()
			if !event.Response.ID.IsZero() {
				collector.startedResponseID = event.Response.ID
			}
		}
		return "", "", nil
	case NativeEvent, MediaReceived:
		return "", "", streamIssue(UnsupportedCapability, "/type", "bounded response collection cannot represent native or realtime media events")
	case OperationFailed, OperationCancelled:
		return "", "", streamIssue(UpstreamContractViolation, "/type", "generation ended with "+string(event.Type))
	case ResponseFinished:
		collector.materializeTexts()
		collector.materializeMetadata()
		if err := collector.finishTools(); err != nil {
			return "", "", err
		}
		if event.Response != nil {
			if len(event.Response.Content) > 0 && len(collector.items) > 0 {
				compare := collectedOutput
				if collector.containers {
					compare = collectedContainers
				}
				actual, err := EncodeValue(compare(collector.response.Content))
				if err != nil {
					return "", "", err
				}
				expected, err := EncodeValue(compare(event.Response.Content))
				if err != nil {
					return "", "", err
				}
				if !equalValues(actual, expected) {
					return "", "", streamIssue(UpstreamContractViolation, "/response/content", "terminal content differs from streamed items")
				}
			}
			content, id, model := collector.response.Content, collector.response.ID, collector.response.Model
			attributes, metadata := collector.response.Attributes, collector.response.Metadata
			snapshot := *event.Response
			snapshot.Attributes = copyObject(attributes)
			for key, value := range event.Response.Attributes {
				snapshot.Attributes[key] = value
			}
			snapshot.Metadata, _ = mergeCollectedMetadata(metadata, event.Response.Metadata)
			if snapshot.ID.IsZero() {
				snapshot.ID = id
			}
			if snapshot.Model.IsZero() {
				snapshot.Model = model
			}
			if len(snapshot.Content) == 0 {
				snapshot.Content = content
			}
			if err := collector.setResponse(snapshot, true); err != nil {
				return "", "", err
			}
			collector.ownServerResponseContent()
		}
		clear(collector.texts)
		return "", "", nil
	case ItemStarted, ItemDelta, ItemSnapshot, ItemFinished:
		return collector.collectItem(event.streamItemInput)
	default:
		return "", "", nil
	}
}

// collectUnmapped keeps wire fields without a declared mapping instead of
// discarding them: relays attach billing and vendor metadata to stream frames,
// and same-wire replay preserves those for gateway clients. Collected
// responses carry the same evidence under Attributes["wire:stream"], bounded
// by the shared buffer limit.
func (collector *ResponseCollector) collectUnmapped(native *Native) error {
	size := native.Value.Len()
	if err := collector.checkRetainedBytes(collector.bytes + size); err != nil {
		return err
	}
	if err := collector.reserveItems(1); err != nil {
		return err
	}
	collector.bytes += size
	collector.unmappedBytes += size
	collector.unmapped = append(collector.unmapped, native.Value)
	return nil
}

func (collector *ResponseCollector) attachUnmapped(response *Response) {
	if len(collector.unmapped) == 0 {
		return
	}
	value, err := EncodeValue(collector.unmapped)
	if err != nil {
		return
	}
	if response.Attributes == nil {
		response.Attributes = Object{}
	}
	response.Attributes["wire:stream"] = value
}

// A terminal may wrap streamed leaves in output messages. Compare generated
// payloads here; the returned terminal still retains its complete identities
// and native attributes. Wire fidelity is verified separately by frame replay.
func collectedOutput(nodes []Node) []Node {
	var output []Node
	for _, node := range nodes {
		node = CanonicalReasoning(node)
		if node.Kind == MessageNode {
			if len(node.Children) > 0 {
				children := cloneNodes(node.Children)
				for i := range children {
					children[i].Metadata = mergeNodeMetadata(children[i].Metadata, node.Metadata)
				}
				output = append(output, collectedOutput(children)...)
				continue
			}
		}
		node.Native = nil
		node.Source = nil
		node.Metadata = comparableMetadata(node.Metadata)
		if node.Kind != ServerToolNode {
			node.ID, node.Status = Value{}, Value{}
		}
		node.Children = comparableNodes(node.Children)
		if node.ReasoningContent != nil {
			node.ReasoningContent = comparableNodes(node.ReasoningContent)
			if node.ReasoningContent == nil {
				node.ReasoningContent = []Node{}
			}
		}
		output = append(output, node)
	}
	return output
}

func (collector *ResponseCollector) collectItem(event streamItemInput) (NodeKind, string, error) {
	key, err := event.key(collector.replay.identities)
	if err != nil {
		return "", "", err
	}
	if collector.replay.items[key].kind == ServerToolNode {
		return collector.collectServerTool(key, event)
	}
	if event.Type == ItemStarted {
		node := *event.Item
		node.Children = cloneNodes(node.Children)
		node.ReasoningContent = cloneNodes(node.ReasoningContent)
		collector.registerItem(key, event, node)
		collector.texts[key] = &collectedText{}
	}
	item := collector.item(key)
	isDeferred, err := collector.deferMetadataDelta(key, event)
	if err != nil {
		return "", "", err
	}
	if !isDeferred {
		collector.materializeItemMetadata(key)
	}
	if event.Item != nil {
		item.Metadata = mergeNodeMetadata(item.Metadata, event.Item.Metadata)
		if !event.Item.Name.IsZero() {
			item.Name = event.Item.Name
		}
		if !event.Item.CallID.IsZero() {
			item.CallID = event.Item.CallID
		}
		if !event.Item.Status.IsZero() {
			item.Status = event.Item.Status
		}
		if !event.Item.ID.IsZero() {
			item.ID = event.Item.ID
		}
		if event.Item.Resources != nil {
			item.Resources = append([]Resource(nil), event.Item.Resources...)
		}
		if event.Type != ItemStarted && event.Item.Children != nil && item.Kind != MessageNode && !collector.replay.items[key].hasSummaryChildren {
			item.Children = append([]Node(nil), event.Item.Children...)
		}
		if event.Type != ItemStarted && event.Item.ReasoningContent != nil && !collector.replay.items[key].hasContentChildren {
			item.ReasoningContent = cloneNodes(event.Item.ReasoningContent)
		}
		if event.Item.Cache != nil {
			item.Cache = append([]CacheIntent(nil), event.Item.Cache...)
		}
		if event.Item.Attributes != nil {
			item.Attributes = make(Object, len(event.Item.Attributes))
			for key, value := range event.Item.Attributes {
				item.Attributes[key] = value
			}
		}
	}
	if !isDeferred {
		if err := collector.mergeEventMetadata(key, event); err != nil {
			return "", "", err
		}
	}
	if !event.CallID.IsZero() {
		item.CallID = event.CallID
	}
	if event.Item != nil || !event.CallID.IsZero() || (!isDeferred && len(event.Metadata) != 0) {
		if err := collector.accountItemMetadata(key, *item); err != nil {
			return "", "", err
		}
	}
	value := event.Delta
	isSnapshot := IsItemSnapshot(event.Type)
	if isSnapshot && event.Item != nil {
		value = event.Item.Payload
		if event.Item.Input != nil {
			value = event.Item.Input.Value
		}
	}
	buffer := collector.texts[key]
	var delta string
	if !value.IsZero() {
		if item.Kind == ToolCallNode && isSnapshot && item.Input.Kind == JSONInput {
			delta = string(value.Bytes())
		} else {
			delta, err = readString(value)
			if err != nil {
				return "", "", err
			}
		}
		if isSnapshot {
			if item.Kind == ToolCallNode && item.Input.Kind == JSONInput {
				delta, err = JSONToolSnapshotSuffix(buffer.String(), delta)
				if err != nil {
					return "", "", err
				}
			} else {
				delta = delta[buffer.Len():]
			}
		} // Replay already verified the prefix.
		if err := collector.checkRetainedBytes(collector.bytes + len(delta)); err != nil {
			return "", "", err
		}
		buffer.WriteString(delta)
		collector.bytes += len(delta)
	}
	if item.Kind != ToolCallNode {
		if item.ReasoningForm != "" || item.Kind == MessageNode {
			return item.Kind, "", nil
		}
		for _, resource := range item.Resources {
			if resource.Kind == "encrypted_content" && item.Payload.IsZero() && !buffer.dirty {
				return item.Kind, "", nil
			}
		}
		buffer.dirty = true
		if event.Collection != "" {
			if event.Type == ItemFinished {
				collector.materializeText(key)
				collector.materializeItemMetadata(key)
			}
			return ReasoningNode, delta, nil
		}
		return item.Kind, delta, nil
	}
	if event.Type == ItemFinished {
		input := StringValue(buffer.String())
		if item.Input.Kind == JSONInput {
			input, err = ParseValue([]byte(buffer.String()))
			if err != nil {
				return "", "", err
			}
		}
		item.Input = &ToolInput{Kind: item.Input.Kind, Value: input}
	}
	return item.Kind, "", nil
}

func (collector *ResponseCollector) registerItem(key string, event streamItemInput, node Node) {
	parent := collector.replay.items[key].parent
	if parent == "" {
		collector.items[key] = collectedPosition{index: len(collector.response.Content)}
		for len(collector.topKeys) < len(collector.response.Content) {
			collector.topKeys = append(collector.topKeys, "")
		}
		collector.topKeys = append(collector.topKeys, key)
		collector.response.Content = append(collector.response.Content, node)
	} else {
		parentNode := collector.item(parent)
		children := &parentNode.Children
		if event.Collection == "reasoning_content" {
			children = &parentNode.ReasoningContent
		}
		collector.items[key] = collectedPosition{parent: parent, collection: event.Collection, index: len(*children)}
		*children = append(*children, node)
	}
	collector.containers = collector.containers || node.Kind == MessageNode
}

func (collector *ResponseCollector) accountItemMetadata(key string, node Node) error {
	// Text and input bytes are accounted by their independent accumulators.
	node.Payload = Value{}
	item := collector.replay.items[key]
	if node.Kind == MessageNode || item.hasSummaryChildren {
		node.Children = nil // Associated children have independent budgets.
	}
	if item.hasContentChildren {
		node.ReasoningContent = nil
	}
	if node.Input != nil {
		node.Input = &ToolInput{Kind: node.Input.Kind}
	}
	encoded, err := EncodeValue(node)
	if err != nil {
		return err
	}
	size := len(encoded.Bytes())
	bytes := collector.bytes - collector.metadata[key] + size
	if err := collector.checkRetainedBytes(bytes); err != nil {
		return err
	}
	collector.bytes, collector.metadata[key] = bytes, size
	return nil
}

// Finish requires a real terminal and includes usage arriving after completion.
func (collector *ResponseCollector) Finish() (*Response, error) {
	if collector.isReleased {
		return nil, streamIssue(InvalidAssociation, "/state", "released response collector cannot finish")
	}
	if collector.failure != nil {
		return nil, collector.failure
	}
	if err := collector.replay.Finish(); err != nil {
		return nil, err
	}
	collector.materializeTexts()
	collector.materializeMetadata()
	if err := collector.collectUsage(); err != nil {
		collector.failure = err
		return nil, err
	}
	for i := range collector.response.Content {
		collector.response.Content[i] = CanonicalReasoning(collector.response.Content[i])
	}
	collector.attachUnmapped(&collector.response)
	if _, err := measureSemanticValue(&collector.response, collector.replay.limits); err != nil {
		return nil, err
	}
	collector.hasResult = true
	return &collector.response, nil
}

// Partial returns a snapshot for diagnostics after interruption. It is never a
// successful terminal and cannot authorize execution of incomplete tool calls.
func (collector *ResponseCollector) Partial() (*Response, error) {
	if collector.isReleased {
		return nil, streamIssue(InvalidAssociation, "/state", "released response collector cannot produce a snapshot")
	}
	collector.materializeTexts()
	collector.materializeMetadata()
	partial := collector.response
	partial.Status = StringValue("incomplete")
	partial.Usage = collector.replay.Usage()
	collector.attachUnmapped(&partial)
	value, err := EncodeValue(partial)
	if err != nil {
		return nil, err
	}
	if err := checkResourceValue(value, collector.replay.limits, "collect.partial"); err != nil {
		return nil, err
	}
	var result Response
	if err := value.Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Release drops accumulation and validation state after its consumer settles.
// A successful Finish result keeps its response storage; Partial owns a copy.
func (collector *ResponseCollector) Release() {
	collector.retention.release()
	collector.replay.Release()
	var response Response
	if collector.hasResult {
		response = collector.response
	}
	*collector = ResponseCollector{response: response, replay: collector.replay, hasResult: collector.hasResult, isReleased: true}
}

func (collector *ResponseCollector) finishTools() error {
	for key := range collector.items {
		item := collector.item(key)
		if item.Kind != ToolCallNode || collector.replay.items[key].isFinished {
			continue
		}
		input := StringValue(collector.texts[key].String())
		if item.Input.Kind == JSONInput {
			var err error
			input, err = ParseValue([]byte(collector.texts[key].String()))
			if err != nil {
				return err
			}
		}
		item.Input = &ToolInput{Kind: item.Input.Kind, Value: input}
	}
	return nil
}

// IsItemSnapshot 判定事件是否携带全量快照（非增量 delta）。
func IsItemSnapshot(eventType EventType) bool { return eventType != ItemDelta }

func mergeCollectedMetadata(left, right []ResponseMetadata) ([]ResponseMetadata, bool) {
	out := left
	hasChanged := false
	for _, m := range right {
		if m.Location != "response" && m.Location != "usage" {
			continue
		}
		position := metadataPosition(out, m)
		if position >= 0 && out[position] == m {
			continue
		}
		if !hasChanged {
			out = append([]ResponseMetadata(nil), left...)
			hasChanged = true
		}
		if position < 0 {
			out = append(out, m)
		} else {
			out[position] = m
		}
	}
	return out, hasChanged
}

// Node metadata snapshots replace earlier values. Explicit append updates are
// materialized before merging; response, usage and transport metadata retain
// their own owners instead of migrating to content items.
func mergeNodeMetadata(left, right []ResponseMetadata) []ResponseMetadata {
	out := append([]ResponseMetadata(nil), left...)
	for _, m := range right {
		if m.Location == "response" || m.Location == "usage" || strings.HasPrefix(m.Location, "event:") {
			continue
		}
		found := false
		for i := range out {
			if out[i].Codec == m.Codec && out[i].Location == m.Location && out[i].Name == m.Name {
				out[i], found = m, true
				break
			}
		}
		if !found {
			out = append(out, m)
		}
	}
	return out
}

// --- response_contract.go ---

func CheckResponse(response *Response, target Target, limits Limits) []ConversionIssue {
	var content []Node
	if response != nil {
		content = response.Content
	}
	return checkResponseContent(response, content, target, limits)
}

func checkResponseContent(response *Response, content []Node, target Target, limits Limits) []ConversionIssue {
	return checkResponseRegions(response, slices.Values(content), target, limits)
}

func checkResponseRegions(response *Response, content iter.Seq[Node], target Target, limits Limits) []ConversionIssue {
	check := capabilityCheck{target: target, limits: limits}
	if response == nil || response.SchemaVersion != ProtocolCoreVersion {
		check.add(InvalidInput, "/schemaVersion", "", "missing response or unsupported semantic version")
		return check.issues
	}
	check.metadataSnapshot(response.Metadata, "/metadata")
	var buffer [256]byte
	check.contentIterator(content, diagnosticPath(buffer[:0]).suffix("/content"), 1, false)
	check.usage(response.Usage, "/usage")
	return check.issues
}

func (check *capabilityCheck) usage(usage *Usage, path string) {
	if usage == nil {
		return
	}
	check.require(UsageCapability, path)
	if err := ValidateUsageArithmetic(usage); err != nil {
		check.add(InvalidInput, path, UsageCapability, err.Error())
	}
	if usage.Input != nil && usage.Output != nil && usage.Output.Count >= 0 && usage.Input.Count > math.MaxInt64-usage.Output.Count {
		check.add(LimitExceeded, path, UsageCapability, "combined token count exceeds the supported integer range")
	}
	validate := func(counter *Counter, location string) {
		if counter != nil && (counter.Count < 0 || (counter.Origin != ObservedCount && counter.Origin != InferredCount && counter.Origin != PlaceholderCount)) {
			check.add(InvalidInput, location, UsageCapability, "usage counters require a nonnegative count and observed/inferred/placeholder origin")
		}
	}
	for _, entry := range []struct {
		name  string
		count *Counter
	}{
		{"input", usage.Input}, {"output", usage.Output}, {"total", usage.Total}, {"cacheRead", usage.CacheRead}, {"cacheCreation", usage.CacheCreation},
	} {
		validate(entry.count, path+"/"+entry.name)
	}
	for name, counter := range usage.Details {
		validate(&counter, path+"/details/"+escapePointer(name))
	}
}

// CheckEvent checks a single event's shape and declared capabilities. Ordered
// lifecycle validation belongs to StreamState, which is unique to a session.
func CheckEvent(event Event, target Target, limits Limits) []ConversionIssue {
	check := capabilityCheck{target: target, limits: limits}
	if event.SchemaVersion != ProtocolCoreVersion {
		check.add(InvalidInput, "/schemaVersion", "", "unsupported semantic event version")
		return check.issues
	}
	if err := restoreProtectedEvent(&event, event.auxiliary, event.omittedAuxiliary, event.controlReceipt, event.omittedControl, false); err != nil {
		check.add(UnsupportedNative, "/native", "", err.Error())
		return check.issues
	}
	if event.omittedAuxiliary != nil && !isOmittedAuxiliaryEvent(event, target) {
		check.add(UnsupportedNative, "/native", "", "auxiliary omission belongs to a different target or scope")
		return check.issues
	}
	if event.omittedControl != nil && !isOmittedControlEvent(event, target) {
		check.add(UnsupportedNative, "/control", "", "control omission belongs to a different target, mapping or scope")
		return check.issues
	}
	if event.Control != nil && event.Type != ControlUpdated {
		check.add(InvalidInput, "/control", "", "control state requires its isolated event type")
		return check.issues
	}
	if event.Unmapped == nil && len(event.UnmappedPaths) != 0 {
		check.add(InvalidInput, "/unmappedPaths", "", "source field paths require unmapped wire evidence")
	}
	if event.Unmapped != nil {
		for _, path := range check.unmappedEventPaths(event.UnmappedPaths) {
			check.require(NativeExtensionsCapability, path)
			check.native(event.Unmapped, path)
		}
	}
	check.eventParent(event.Type, event.ParentID, event.Collection, event.Item)
	switch event.Type {
	case ControlUpdated:
		if event.Control == nil || event.controlReceipt == nil {
			check.add(UnsupportedNative, "/control", "", "control state requires a validated source wire receipt")
		} else {
			check.require(ControlStateCapability, "/control")
			if !CanPreserveNative(event.Control.Source, target) {
				check.add(UnsupportedNative, "/control", "", "control state requires an explicit target disposition")
			}
			if !CheckScope(event.Control.Source.Scope, target.Scope) {
				check.add(ResourceScopeMismatch, "/control", "", "control state scope differs from target")
			}
			if event.Native != nil && (!event.controlReceipt.canReplayNative || event.controlReceipt.encoderHash != target.eventEncoderHash || event.controlReceipt.decoderHash != target.eventDecoderHash) {
				check.add(UnsupportedNative, "/native", "", "control native replay requires source preservation and equivalent event mappings")
			}
		}
	case SessionStarted, SessionConfigured, SessionConfigure, InputCommit, ResponseCreate, ResponseCancel, SessionClose:
		check.require(SessionsCapability, "/type")
	case InputAppend:
		check.require(SessionsCapability, "/type")
		if event.Item == nil {
			check.add(InvalidInput, "/item", "", "input append requires an ordered content item")
		}
	case ToolResultSubmitted:
		check.require(SessionsCapability, "/type")
		if event.Item == nil || event.Item.Kind != ToolResultNode || event.Item.Payload.IsZero() {
			check.add(InvalidInput, "/item", "", "tool result submission requires an associated result payload")
		} else {
			check.requireName(event.Item.CallID, "/item/callId")
		}
	case ResponseStarted, ResponseFinished, OperationCancelled:
	case ItemStarted, ItemDelta, ItemSnapshot, ItemFinished:
		check.eventItemAssociation(event.Type, event.ItemID, event.CallID, event.Index, event.Item, event.Delta)
	case UsageUpdated:
		if event.Usage == nil {
			check.add(InvalidInput, "/usage", UsageCapability, "usage event requires counters")
		}
	case MetadataUpdated:
		// Projection may remove all recognized metadata. This remains a no-op,
		// not an observation of zero tokens and not a native extension escape.
	case OperationFailed:
		if event.Error.IsZero() || event.Error.IsNull() {
			check.add(InvalidInput, "/error", "", "failure event requires an error")
		}
	case MediaReceived:
		check.require(RealtimeMediaCapability, "/media")
		if event.Media == nil || event.Media.Type == "" || event.Media.Format == "" || event.Media.Reference.ID.IsZero() {
			check.add(InvalidInput, "/media", RealtimeMediaCapability, "media event requires format, type and payload reference")
		}
	case NativeEvent:
		check.require(NativeExtensionsCapability, "/native")
		check.native(event.Native, "/native")
	default:
		check.add(InvalidInput, "/type", "", fmt.Sprintf("unknown event type %q", event.Type))
	}
	check.eventMetadata(event.Type, event.Metadata)
	check.usage(event.Usage, "/usage")
	check.eventItem(event.Type, event.Item)
	if event.Response != nil {
		check.issues = append(check.issues, CheckResponse(event.Response, target, limits)...)
	}
	if event.Request != nil {
		check.issues = append(check.issues, CheckRequest(event.Request, target, limits)...)
	}
	return check.issues
}

func (check *capabilityCheck) eventParent(kind EventType, parentID Value, collection string, item *Node) {
	if !parentID.IsZero() {
		check.requireName(parentID, "/parentId")
		switch kind {
		case ItemStarted, ItemDelta, ItemSnapshot, ItemFinished:
		default:
			check.add(InvalidAssociation, "/parentId", "", "only item lifecycle events can reference a parent")
		}
	}
	if collection == "" {
		return
	}
	if collection != "summary" && collection != "reasoning_content" {
		check.add(InvalidAssociation, "/collection", "", "unknown reasoning child collection")
	}
	if parentID.IsZero() {
		check.add(InvalidAssociation, "/collection", "", "reasoning collection requires a parent")
	}
	if item != nil && item.Kind != TextNode {
		check.add(InvalidAssociation, "/item/kind", "", "reasoning collection children must be text")
	}
}

func (check *capabilityCheck) eventItemAssociation(kind EventType, itemID, callID Value, ordinal *int, item *Node, delta Value) {
	if itemID.IsZero() && callID.IsZero() && ordinal == nil {
		check.add(InvalidAssociation, "/itemId", "", "item events require a stable item, call or index identity")
	}
	if kind != ItemDelta {
		return
	}
	if item != nil && item.Kind == ServerToolNode {
		if !delta.IsZero() {
			check.add(InvalidInput, "/delta", ServerToolsCapability, "server progress cannot also contain input text")
		}
	} else if delta.IsZero() {
		check.add(InvalidInput, "/delta", "", "delta event requires a payload")
	}
}

func (check *capabilityCheck) eventMetadata(kind EventType, fields []ResponseMetadata) {
	for index, metadata := range fields {
		check.metadataValue(metadata, fmt.Sprintf("/metadata/%d", index))
		if metadata.Update == "" {
			continue
		}
		path := fmt.Sprintf("/metadata/%d/update", index)
		if metadata.Update != "append" || kind != ItemDelta || metadata.Location == "response" || metadata.Location == "usage" || strings.HasPrefix(metadata.Location, "event:") {
			check.add(InvalidInput, path, "", "append metadata requires an item delta and item-owned array")
		} else if !metadata.Value.IsArray() {
			check.add(InvalidInput, fmt.Sprintf("/metadata/%d/value", index), "", "append metadata requires an array")
		}
	}
}

func (check *capabilityCheck) eventItem(kind EventType, item *Node) {
	if item != nil {
		if item.Kind == ServerToolNode && kind == ItemDelta {
			check.serverToolHeader(*item, "/item")
		} else if item.Kind == ToolCallNode && kind != ItemFinished {
			check.metadataSnapshot(item.Metadata, "/item/metadata")
			if item.Input == nil || (item.Input.Kind != JSONInput && item.Input.Kind != TextInput) {
				check.add(InvalidInput, "/item/input/kind", "", "streamed tool item requires an input kind")
			} else if item.Input.Kind == JSONInput {
				check.require(FunctionToolsCapability, "/item")
			} else {
				check.require(FreeTextToolsCapability, "/item")
			}
			check.cache(item.Cache, "/item/cache")
			check.resources(item.Resources, "/item/resources")
		} else if item.Kind != ToolResultNode {
			check.content([]Node{*item}, "/item", 1, false)
		}
	}
}

func (check *capabilityCheck) unmappedEventPaths(paths []string) []string {
	if len(paths) == 0 {
		return []string{"/unmapped"}
	}
	if len(paths) > check.limits.Nodes {
		check.add(LimitExceeded, "/unmappedPaths", "", "source field path count exceeds the node limit")
		return nil
	}
	paths = append([]string(nil), paths...)
	for index, path := range paths {
		if _, err := parsePointer(path); err != nil || path == "" {
			check.add(InvalidInput, fmt.Sprintf("/unmappedPaths/%d", index), "", "source field path must be a nonempty JSON pointer")
			return nil
		}
	}
	sort.Strings(paths)
	return paths
}

// --- response_metadata.go ---

type ResponseMetadata struct {
	// Meaning identifies the core semantics declared by the owning source mapping.
	// Value retains the source representation for its own encoder. Shared scalar
	// meanings and token probabilities already use their canonical Value shape.
	Meaning string `json:"meaning,omitempty"`
	// References contains canonical URL references, independent of wire citation
	// wrappers: [{"url":...,"title":...,"start":...,"end":...}]. Other meanings
	// leave this absent; opaque resource citations never acquire URL semantics.
	References  Value  `json:"references,omitzero"`
	Name        string `json:"name"`
	Location    string `json:"location"`
	Codec       string `json:"codec"`
	SourceCodec string `json:"sourceCodec"`
	Path        string `json:"path"`
	Value       Value  `json:"value"`
	// Update is append only for an item delta; collected metadata is a snapshot.
	Update string `json:"update,omitempty"`
}

func validateCoreMetadataValue(field ResponseMetadata, path string) error {
	if field.Meaning == "url-references" {
		return validateMetadataReferences(field.References, path+"/references")
	}
	if !field.References.IsZero() {
		return streamIssue(InvalidInput, path+"/references", "canonical URL references require their declared metadata meaning")
	}
	if field.Meaning == "token-probabilities" {
		return validateCoreLogprobs(field)
	}
	switch field.Meaning {
	case metadataImageCompression, metadataInputTransformations:
		return validateResponseObservation(field)
	case "service-tier":
		if field.Value.IsNull() {
			return nil
		}
		fallthrough
	case "visible-text", "padding":
		var value string
		if field.Value.IsZero() || field.Value.IsNull() || field.Value.Decode(&value) != nil {
			return streamIssue(InvalidInput, field.Path, "core metadata meaning requires a string value")
		}
	case "buffering":
		var value bool
		if field.Value.IsZero() || field.Value.IsNull() || field.Value.Decode(&value) != nil {
			return streamIssue(InvalidInput, field.Path, "buffering metadata requires a boolean value")
		}
	}
	return nil
}

func validateMetadataReferences(value Value, path string) error {
	var references []Value
	if value.IsZero() || value.IsNull() || value.Decode(&references) != nil {
		return streamIssue(InvalidInput, path, "canonical URL references require an array")
	}
	for index, reference := range references {
		location := fmt.Sprintf("%s/%d", path, index)
		fields, err := reference.ReadObject()
		if err != nil || len(fields) != 4 {
			return streamIssue(InvalidInput, location, "URL reference requires url, title, start and end")
		}
		for _, name := range []string{"url", "title"} {
			var text string
			if fields[name].IsZero() || fields[name].IsNull() || fields[name].Decode(&text) != nil {
				return streamIssue(InvalidInput, location+"/"+name, "URL reference field requires a string")
			}
		}
		var start, end int64
		if fields["start"].IsZero() || fields["start"].IsNull() || fields["start"].Decode(&start) != nil || start < 0 {
			return streamIssue(InvalidInput, location+"/start", "URL reference start requires a nonnegative integer")
		}
		if fields["end"].IsZero() || fields["end"].IsNull() || fields["end"].Decode(&end) != nil || end < start {
			return streamIssue(InvalidInput, location+"/end", "URL reference end requires an integer at or after its start")
		}
	}
	return nil
}

func validateCoreLogprobs(field ResponseMetadata) error {
	if field.Location != "content" {
		return streamIssue(InvalidInput, field.Path, "token probabilities require a content owner")
	}
	return validateLogprobTokens(field.Value, field.Path)
}

func validateLogprobTokens(value Value, at string) error {
	var entries []Value
	if value.IsNull() || value.Decode(&entries) != nil {
		return streamIssue(InvalidInput, at, "logprobs must be an array")
	}
	var token func(Value, string, bool) error
	token = func(value Value, at string, top bool) error {
		fields, err := value.ReadObject()
		if err != nil {
			return streamIssue(InvalidInput, at, "logprob token must be an object")
		}
		for k := range fields {
			if k != "token" && k != "logprob" && k != "bytes" && !(k == "top_logprobs" && !top) {
				return streamIssue(UnsupportedCapability, at+"/"+k, "unknown token probability field")
			}
		}
		var text string
		var prob float64
		if fields["token"].IsNull() || fields["token"].Decode(&text) != nil {
			return streamIssue(InvalidInput, at+"/token", "token must be a string")
		}
		if fields["logprob"].IsNull() || fields["logprob"].Decode(&prob) != nil {
			return streamIssue(InvalidInput, at+"/logprob", "logprob must be a number")
		}
		if b := fields["bytes"]; !b.IsZero() && !b.IsNull() {
			var bytes []int
			if b.Decode(&bytes) != nil {
				return streamIssue(InvalidInput, at+"/bytes", "token bytes must be an integer array")
			}
			for _, n := range bytes {
				if n < 0 || n > 255 {
					return streamIssue(InvalidInput, at+"/bytes", "byte outside 0..255")
				}
			}
		}
		if alternatives := fields["top_logprobs"]; !alternatives.IsZero() && !alternatives.IsNull() {
			var a []Value
			if alternatives.Decode(&a) != nil {
				return streamIssue(InvalidInput, at+"/top_logprobs", "expected array")
			}
			for i, v := range a {
				if err := token(v, fmt.Sprintf("%s/top_logprobs/%d", at, i), true); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for i, v := range entries {
		if err := token(v, fmt.Sprintf("%s/%d", at, i), false); err != nil {
			return err
		}
	}
	return nil
}

// --- response_observation.go ---

const (
	metadataImageCompression     = "image-context-compression"
	metadataInputTransformations = "input-transformations"
	transformationKindReasoning  = "reasoning"
	transformationActionRemove   = "remove"
	transformationFieldCount     = 4
	transformationOrganization   = "organization-mismatch"
	transformationEndUser        = "end-user-mismatch"
	transformationModel          = "model-mismatch"
	transformationPrefix         = "prefix-mismatch"
	transformationTurnBoundary   = "turn-boundary"
)

// Observations describe completed source behavior; they confer no permission
// to repeat a transformation or resolve an identity in another source scope.
func validateResponseObservation(field ResponseMetadata) error {
	if field.Location != "response" {
		return streamIssue(InvalidInput, field.Path, "response observation requires a response owner")
	}
	if field.Value.IsNull() {
		return nil
	}
	if field.Meaning == metadataInputTransformations {
		return validateInputTransformations(field.Value, field.Path)
	}
	var isEnabled bool
	if field.Value.Decode(&isEnabled) != nil {
		return streamIssue(InvalidInput, field.Path, "image compression observation requires a boolean or null")
	}
	return nil
}

func validateInputTransformations(value Value, path string) error {
	var transformations []Value
	if value.Decode(&transformations) != nil {
		return streamIssue(InvalidInput, path, "input transformations require an ordered array or null")
	}
	for index, transformation := range transformations {
		location := path + "/" + strconv.Itoa(index)
		fields, err := transformation.ReadObject()
		if err != nil || len(fields) != transformationFieldCount {
			return streamIssue(InvalidInput, location, "input transformation requires sourceItemId, kind, action and reason")
		}
		if !fields["sourceItemId"].IsStringValue() || fields["sourceItemId"].IsString("") {
			return streamIssue(InvalidInput, location+"/sourceItemId", "source item identity requires a nonempty string")
		}
		if !fields["kind"].IsString(transformationKindReasoning) {
			return streamIssue(InvalidInput, location+"/kind", "input transformation kind must be reasoning")
		}
		if !fields["action"].IsString(transformationActionRemove) {
			return streamIssue(InvalidInput, location+"/action", "input transformation action must be remove")
		}
		if !hasTransformationReason(fields["reason"]) {
			return streamIssue(InvalidInput, location+"/reason", "input transformation reason has no declared core meaning")
		}
	}
	return nil
}

func hasTransformationReason(value Value) bool {
	var reason string
	if value.Decode(&reason) != nil {
		return false
	}
	switch reason {
	case transformationOrganization, transformationEndUser, transformationModel, transformationPrefix, transformationTurnBoundary:
		return true
	}
	return false
}

// --- response_output_validation.go ---

func (compiled *Compiled) ValidateResponseOutput(ctx context.Context, before, after Value, options EvaluationContext) error {
	ctx = options.withWireValidationContext(ctx)
	if before.raw == after.raw &&
		(options.continuation == nil || (!options.continuation.HasPending() && options.continuation.check(compiled, EncodeResponse, options.Scope) == nil)) {
		if scope := scopedWireValidation(ctx); scope != nil {
			if validator, ok := compiled.selectFinalWireContract(EncodeResponse).contextValidator.(*specWireValidator); ok {
				key := wireValidationReceipt{compiled: compiled, span: spanIdentity(after.raw), direction: EncodeResponse, limits: compiled.limits, validator: validator}
				scope.mu.Lock()
				hit := scope.spec == key && scope.noResponseRanges
				scope.mu.Unlock()
				if hit {
					return ctx.Err()
				}
			}
		}
	}
	options = options.withInputView(after)
	view := options.inputView
	if err := compiled.validateWireInputView(ctx, EncodeResponse, view, compiled.limits, compiled.selectFinalWireContract(EncodeResponse)); err != nil {
		return err
	}
	if err := compiled.validateResponseRanges(ctx, before, view); err != nil {
		return compiled.mappingError(EncodeResponse, err)
	}
	return compiled.validateContinuationResponseView(ctx, view, options)
}

func (compiled *Compiled) validateResponseRanges(ctx context.Context, before Value, after *inputView) error {
	declarations := compiled.mappings[EncodeResponse].deliveryRanges
	if len(declarations) == 0 {
		return nil
	}
	prior := after
	if before.raw != after.value.raw {
		prior = newInputView(before)
	}
	beforeState := deliveryEvaluation(ctx, prior, compiled.limits)
	afterState := deliveryEvaluation(ctx, after, compiled.limits)
	return checkResponseRangeDeclarations(declarations, beforeState, afterState, prior == after)
}

func checkResponseRangeDeclarations(declarations []compiledDeliveryRange, beforeState, afterState evaluation, unchanged bool) error {
	for _, declaration := range declarations {
		afterRanges, err := declaration.readRanges(afterState)
		if err != nil {
			return err
		}
		if len(afterRanges) == 0 {
			continue
		}
		beforeTexts, err := declaration.readTexts(beforeState)
		if err != nil {
			return err
		}
		afterTexts, beforeRanges := beforeTexts, afterRanges
		if !unchanged {
			afterTexts, err = declaration.readTexts(afterState)
			if err != nil {
				return err
			}
			beforeRanges, err = declaration.readRanges(beforeState)
			if err != nil {
				return err
			}
		}
		texts := make(map[string]string, len(beforeTexts))
		for _, text := range beforeTexts {
			texts[text.key] = text.text
		}
		positions := make(map[string]*deliveryTextPositions, len(afterTexts))
		measure := func(text string) (int64, error) { return declaration.measureText(afterState, text) }
		for _, text := range afterTexts {
			original, exists := texts[text.key]
			if !exists {
				continue
			}
			position := &deliveryTextPositions{}
			if err := position.append(original, text.text, measure); err != nil {
				return err
			}
			positions[text.key] = position
		}
		references := make(map[[2]string]deliveryRangeObservation, len(beforeRanges))
		for _, reference := range beforeRanges {
			references[[2]string{reference.key, reference.id}] = reference
		}
		for _, reference := range afterRanges {
			original, exists := references[[2]string{reference.key, reference.id}]
			position := positions[reference.key]
			if !exists || position == nil {
				return deliveryRangeIssue(InvalidAssociation, reference.path, "reference has no proven original text association")
			}
			start, end, err := position.project(original.start, original.end)
			if err != nil {
				failure := err.(*declaredRejectionError)
				failure.diagnostic.Path = reference.path
				return failure
			}
			if start != reference.start || end != reference.end {
				return deliveryRangeIssue(ConversionRejected, reference.path, "reference indices do not match the proven delivery interval")
			}
		}
	}
	return nil
}

// --- response_workspace.go ---

type responseReplayBinding struct {
	source    *Compiled
	target    *Compiled
	policy    *CompiledConversion
	transport Transport
}

type responseReplaySnapshot struct {
	binding      *responseReplayBinding
	source       Provenance
	wire         Value
	baseline     *Response
	values       Object
	runtime      evaluationRuntime
	instructions bool
}

// WithNativeResponseReplay opts one synchronous HTTP response into reusing its
// own successful decode, pinned to the independent destination decoder.
func (options EvaluationContext) WithNativeResponseReplay(source, target *Compiled, policy *CompiledConversion, transport Transport) EvaluationContext {
	options.responseReplay = nil
	if source != nil && target != nil && transport == HTTPJSON && source.native.Preserve && target.native.Preserve &&
		CanPreserveNative(Provenance{Protocol: source.identity, Direction: DecodeResponse}, target.target(EncodeResponse, options)) &&
		equivalentResponseDecoders(source, target) {
		options.responseReplay = &responseReplayBinding{source, target, policy, transport}
	}
	return options
}

func equivalentResponseDecoders(source, target *Compiled) bool {
	left, right := source.mappings[DecodeResponse], target.mappings[DecodeResponse]
	if !left.canReuseResponseReplay || !right.canReuseResponseReplay {
		return false
	}
	if source == target {
		return true
	}
	return left.definitionHash != "" && left.definitionHash == right.definitionHash && source.limits == target.limits &&
		!left.hasNativeCapture && !left.hasSourceCapture && !left.hasNativeTarget &&
		source.CoreVersion() == target.CoreVersion()
}

func (options EvaluationContext) canReuseResponseDecode(ctx context.Context) bool {
	binding := options.responseReplay
	return binding != nil && binding.transport == HTTPJSON &&
		options.State == nil && options.packageTransaction == nil && options.outputStream == nil &&
		options.inputView == nil && options.valueReader == nil && options.ResolveRequestScope == nil &&
		options.continuation == nil && options.continuationInput == nil
}

func (compiled *Compiled) captureResponseReplay(ctx context.Context, response *Response, options EvaluationContext) {
	if response.Native == nil || !options.canReuseResponseDecode(ctx) || options.responseReplay.source != compiled {
		return
	}
	if options.ClientOutput != nil && compiled.mappings[DecodeResponse].readsResponseIntent {
		return
	}
	options.ClientOutput = nil
	response.Native.responseSnapshot = &responseReplaySnapshot{
		binding: options.responseReplay, source: response.Native.Source, wire: response.Native.Value,
		baseline: cloneCoreResponsePointer(response), values: maps.Clone(options.Values),
		runtime: bindEvaluationRuntime(compiled, DecodeResponse, options), instructions: options.useDocumentInstructions,
	}
}

func (compiled *Compiled) responseReplayBaseline(ctx context.Context, native *Native, options EvaluationContext) (*Response, error) {
	snapshot := native.responseSnapshot
	if snapshot == nil || !options.canReuseResponseDecode(ctx) || snapshot.binding != options.responseReplay || snapshot.binding.target != compiled ||
		snapshot.source != native.Source || native.Source.Scope != options.Scope || spanIdentity(snapshot.wire.raw) != spanIdentity(native.Value.raw) ||
		(snapshot.values == nil) != (options.Values == nil) || !maps.Equal(snapshot.values, options.Values) ||
		snapshot.runtime != bindEvaluationRuntime(compiled, DecodeResponse, options) || snapshot.instructions != options.useDocumentInstructions {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if snapshot.binding.source == compiled {
		return snapshot.baseline, nil
	}
	baseline := cloneCoreResponsePointer(snapshot.baseline)
	return compiled.finishDecodedResponse(native.Value, baseline, options)
}

func equalResponseReplayInput(current, baseline *Response) bool {
	if current == nil || baseline == nil || current.Native == nil || baseline.Native == nil ||
		current.Native.RequestContext != nil || baseline.Native.RequestContext != nil {
		return false
	}
	if current.rangeOrigin != baseline.rangeOrigin {
		return false
	}
	for _, field := range responseFieldComparators {
		if !field.isNative && !field.equal(current, baseline) {
			return false
		}
	}
	return true
}

// --- revision.go ---

var (
	// ErrNotFound identifies a missing draft, immutable revision or report.
	ErrNotFound = errors.New("protocol revision not found")
	// ErrRevisionConflict prevents stale editors from overwriting newer state.
	ErrRevisionConflict = errors.New("protocol revision changed; reload before saving or activating")
)

// Draft is editable JSON, separate from the active immutable revision.
type Draft struct {
	ProtocolID       string            `json:"protocolId"`
	Hash             string            `json:"hash"`
	Definition       Value             `json:"definition"`
	UpdatedAt        time.Time         `json:"updatedAt"`
	Migration        *PackageMigration `json:"migration,omitempty"`
	LegacyDefinition Value             `json:"-"`
}

// Revision is a content-addressed compiled definition retained for rollback.
type Revision struct {
	ProtocolID string    `json:"protocolId"`
	Hash       string    `json:"hash"`
	Definition Value     `json:"definition"`
	CreatedAt  time.Time `json:"createdAt"`
}

// Activation selects one immutable revision for future requests.
type Activation struct {
	ProtocolID   string    `json:"protocolId"`
	RevisionHash string    `json:"revisionHash"`
	Generation   int64     `json:"generation"`
	ActivatedAt  time.Time `json:"activatedAt"`
}

// Repository persists protocol state. Draft and activation updates use
// compare-and-swap hashes; empty expected hashes mean the row must not exist.
type Repository interface {
	SaveProtocolDraft(context.Context, Draft, string) (Draft, error)
	ReadProtocolDraft(context.Context, string) (Draft, error)
	ListProtocolDrafts(context.Context) ([]Draft, error)
	SaveProtocolRevision(context.Context, Revision) error
	ReadProtocolRevision(context.Context, string, string) (Revision, error)
	ListProtocolRevisions(context.Context, string) ([]Revision, error)
	SaveProtocolReport(context.Context, string, string, VerificationReport) error
	ReadProtocolReport(context.Context, string, string) (VerificationReport, error)
	ListProtocolActivations(context.Context) ([]Activation, error)
	SetProtocolActivation(context.Context, string, string, string) (Activation, error)
}

// LegacyRevisionRepository supplies only historical compiler identities for
// content-address validation. Its old reports never authorize execution.
type LegacyRevisionRepository interface {
	LegacyProtocolCompilerVersions(context.Context, string, string) ([]string, error)
}

type legacyRollbackRepository interface {
	ActivateMigratedProtocol(context.Context, Revision, Revision, PackageMigration, VerificationReport, string) (Activation, error)
}

// --- tool_usage.go ---

const imageUsagePrefix = "tools.image_generation."

func validateToolUsageArithmetic(usage *Usage) error {
	check := func(totalName string, parts ...string) error {
		total, hasTotal := usage.Details[imageUsagePrefix+totalName]
		if !hasTotal {
			return nil
		}
		remaining := total.Count
		complete := true
		for _, name := range parts {
			part, exists := usage.Details[imageUsagePrefix+name]
			if !exists {
				complete = false
				continue
			}
			if part.Count < 0 || part.Count > remaining {
				return streamIssue(InvalidInput, "/usage/details/"+imageUsagePrefix+totalName, "hosted image token components exceed subtotal")
			}
			remaining -= part.Count
		}
		if complete && remaining != 0 {
			return streamIssue(InvalidInput, "/usage/details/"+imageUsagePrefix+totalName, "hosted image token components disagree with subtotal")
		}
		return nil
	}
	if err := check("input_tokens", "input.image_tokens", "input.text_tokens"); err != nil {
		return err
	}
	if err := check("output_tokens", "output.image_tokens", "output.text_tokens"); err != nil {
		return err
	}
	return check("total_tokens", "input_tokens", "output_tokens")
}
