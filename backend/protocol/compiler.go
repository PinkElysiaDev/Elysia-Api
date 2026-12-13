package protocol

import (
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/elysia-api/backend/protocol/native"
)

// --- compiler.go ---

var definitionIdentifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// EvaluationContext contains gateway-owned metadata. Scope is supplied by the
// selected model/account binding and cannot be changed by a mapping expression.
type EvaluationContext struct {
	conversion          *streamConversionBinding
	observedNativeFrame Value
	InterleavedThinking bool
	ClientOutput        *ClientOutput
	Scope               Scope
	Values              Object
	State               *EvaluationState
	// Diagnostics collects non-blocking conversion issues for this request.
	// It is gateway-owned; mappings can report through it but cannot read it.
	Diagnostics          *DiagnosticSink
	identity             Identity
	compoundFrame        bool
	transportControl     *bool
	wireLimits           Limits
	valueReader          *valueReader
	inputView            *inputView
	streamInput          *inputView
	continuationInput    *continuationInput
	continuation         *ContinuationBinding
	requestReplay        *requestReplay
	responseReplay       *responseReplayBinding
	responseCurrent      *Response
	wireValidation       *wireValidationScope
	outputStream         *WireStreamValidation
	operation            *operationMetadata
	emissionOffset       int
	packageTransaction   *packageStreamTransaction
	matchingWireOutput   Value
	nativeRegions        *nativeRegionReplay
	disableNativeRegions bool
	previewStreamState   bool
	reuseNativeDocument  bool
	skipNativeFrame      bool

	useDocumentInstructions bool
	readOnlyScopeResolver   bool
	// clientModel records the client-requested model alias for response/event
	// encoding and native frame replay without altering upstream Scope identity.
	clientModel Value
	// ResolveRequestScope is supplied by the gateway after model/authorization
	// lookup. Definitions cannot execute it or replace its returned binding.
	ResolveRequestScope func(*Request) (Scope, error)
}

// WithClientModel attaches a non-empty client-requested model alias for
// response and stream encoding while keeping Scope.Model pinned to the upstream model.
func (options EvaluationContext) WithClientModel(model Value) EvaluationContext {
	var text string
	if model.Decode(&text) == nil && text != "" {
		options.clientModel = model
	}
	return options
}

// WithReadOnlyScopeResolver informs DecodeRequestValue that ResolveRequestScope
// only inspects the request and never mutates it, allowing the finished decoded
// snapshot to serve directly as the request workspace without an upfront clone.
func (options EvaluationContext) WithReadOnlyScopeResolver() EvaluationContext {
	options.readOnlyScopeResolver = true
	return options
}

// Identity returns the immutable definition identity stamped by execution.
// Callers and mapping expressions cannot impersonate another wire revision.
func (options EvaluationContext) Identity() Identity { return options.identity }

// WireLimits exposes the current boundary to built-in native replay only.
func (options EvaluationContext) WireLimits() Limits {
	if options.wireLimits.BufferBytes == 0 {
		return DefaultLimits()
	}
	return options.wireLimits
}

// ConsumeTransportControl prevents a verified payload-free transport frame
// from being replayed as a generation event. Authored mappings cannot set it.
func (options EvaluationContext) ConsumeTransportControl() {
	if options.transportControl != nil {
		*options.transportControl = true
	}
}

// Compiler owns the declarative language and feature catalog. Compiled
// revisions copy configuration and can be shared by concurrent requests.
type Compiler struct {
	limits      Limits
	features    map[string]bool
	featureHash [32]byte
}

// 引擎 feature 键与默认已实现集合：feature 描述引擎自身能力，绝非用户承诺。
const (
	featureWebSocketTransport = "transport.websocket"
	featureAsyncTasks         = "tasks.async"
)

// operationMethodWhitelist 是声明式操作允许的 HTTP 方法集合。
var operationMethodWhitelist = []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodPut, http.MethodPatch}

var defaultFeatures = map[string]bool{
	"conversion.client_output.v1": true,
	ReasoningControlsFeature:      true,
	"conversion.policies.v1":      true,
	"conversion.continuation.v1":  true,
	"mapping.v3":                  true,
	"transport.http_json":         true,
	"transport.sse":               true,
	"transport.ndjson":            true,
}

// NewCompiler validates engine limits and the installed transport features.
// Features describe host support, never protocol-specific conversion behavior.
func NewCompiler(limits Limits, features []string) (*Compiler, error) {
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	compiler := &Compiler{limits: limits, features: maps.Clone(defaultFeatures)}
	for _, feature := range features {
		compiler.features[feature] = true
	}
	featureSet, err := EncodeValue(sortedKeys(compiler.features))
	if err != nil {
		return nil, err
	}
	compiler.featureHash = sha256.Sum256(featureSet.Bytes())
	return compiler, nil
}

type compiledMapping struct {
	preservesDynamicNative         bool
	hasNativeTarget                bool
	hasNativeCapture               bool
	hasSourceCapture               bool
	readsOutputStream              bool
	canReuseRequestOutput          bool
	canReuseRequestDecode          bool
	requestRuntimeReads            runtimeReadMask
	canReuseResponseReplay         bool
	readsResponseIntent            bool
	nativeWhen                     runtimeExpression
	finalCheck                     runtimeExpression
	finalCheckEmptyOK              bool
	finalCheckDefaultStorageCodecs []string
	finalCheckOnlyStorage          bool
	finalCheckWireKeys             []string
	deliveryRanges                 []compiledDeliveryRange
	semanticRanges                 []compiledDeliveryRange
	streamObserver                 runtimeExpression
	failureObservation             runtimeExpression
	capabilities                   CapabilitySet
	outputPlan                     *compiledOutputPlan
	executable                     *documentExecutable
	wireEmission                   *compiledWireEmission
	nativeRegions                  []nativeRegion
	streamState                    *compiledPackageState
	streamFinalizer                runtimeExpression
	hasCoreInputPlan               bool
	hasCoreOutputPlan              bool
	input, output                  *runtimeValueSchema
	frameBatch                     bool
	isEventBatch                   bool
	canDeferEvents                 bool
	definitionHash                 string
}

// Compiled is an immutable protocol revision; mutable event state belongs to a
// request/session, never to this registry object.
type Compiled struct {
	// The executable graph is immutable. This separately synchronized memo
	// stores only reproducible offline evidence, never request/runtime state.
	verification       *verificationMemo
	nativeCodec        *NativeProtocolCodec
	nativeIR           *native.CompiledIR
	specName           string
	hasPathParams      bool
	hasJobControl      bool
	hasSessionOp       bool
	identity           Identity
	definition         *packageArchive
	hash               string
	executionHash      string
	samplesHash        string
	limits             Limits
	explicitLimits     bool
	capabilities       CapabilitySet
	native             NativePolicy
	mappings           map[Direction]compiledMapping
	wireContracts      map[Direction]compiledWireContract
	operations         map[string]Operation
	operationSchemas   map[string]*wireSchemaPlan
	modelPageValidator *runtimeValueSchema
	taskMappings       map[string]map[string]compiledOperationProgram
	modelMappings      map[string]compiledOperationProgram
	modelEncoders      map[string]compiledOperationProgram
	agentMapping       *compiledOperationProgram
	agentClientOutput  []compiledAgentOutputField
	agentEfforts       []string
	agentToolResults   InputKind
	packagePlan        *compiledPackagePlan
}

// Compile strictly parses one authored document and compiles every direction.
// Successful compilation alone does not authorize activation; verification is
// a separate service that binds evidence to Hash and CompilerVersion.
func (compiler *Compiler) Compile(raw []byte) (*Compiled, []ConversionIssue) {
	return compiler.CompilePackage(raw)
}

func checkSessionSamples(samples []SessionSample, operations map[string]Operation, supports func(Direction) bool, stepLimit int, seen map[string]bool) error {
	for _, sample := range samples {
		if sample.ID == "" || seen[sample.ID] {
			return fmt.Errorf("session samples require unique nonempty IDs")
		}
		seen[sample.ID] = true
		operation, exists := operations[sample.Operation]
		if !exists || operation.Transport != WebSocket {
			return fmt.Errorf("session sample %q requires a WebSocket operation", sample.ID)
		}
		if len(sample.Steps) == 0 || len(sample.Steps) > stepLimit {
			return fmt.Errorf("session sample %q has an invalid step count", sample.ID)
		}
		for _, step := range sample.Steps {
			if !isEventDirection(step.Direction) || !supports(step.Direction) || step.Input.IsZero() || step.Expected.IsZero() {
				return fmt.Errorf("session sample %q requires implemented event directions, inputs and expectations", sample.ID)
			}
		}
	}
	return nil
}

func checkOperationEndpoint(name string, operation Operation, limits Limits) error {
	if !definitionIdentifier.MatchString(name) {
		return fmt.Errorf("invalid operation name %q", name)
	}
	if !slices.Contains(OperationKindCatalog(), operation.Kind) {
		return fmt.Errorf("operation %q has unsupported kind", name)
	}
	if !slices.Contains(operationMethodWhitelist, operation.Method) {
		return fmt.Errorf("operation %q has unsupported method", name)
	}
	path, err := url.Parse(operation.Path)
	if err != nil || path.IsAbs() || path.Host != "" || !strings.HasPrefix(operation.Path, "/") || strings.HasPrefix(operation.Path, "//") || path.Fragment != "" || strings.Contains(operation.Path, "\\") {
		return fmt.Errorf("operation %q requires a relative absolute-path endpoint", name)
	}
	if !slices.Contains(TransportCatalog(), operation.Transport) {
		return fmt.Errorf("operation %q has unknown transport", name)
	}
	if err := validateSchema(operation.Input, "/operations/"+name+"/input", 1, limits); err != nil {
		return err
	}
	if operation.Input != nil && (operation.Kind != "generate" || operation.Transport == WebSocket) {
		return fmt.Errorf("operation %q input schema requires HTTP generation; task and session inputs use their own mappings", name)
	}
	return nil
}

func checkOperationFraming(name string, operation Operation) error {
	if operation.Auth.Location != "none" && operation.Auth.Location != "header" && operation.Auth.Location != "query" {
		return fmt.Errorf("operation %q requires auth location none, header or query", name)
	}
	if operation.Auth.Location != "none" && strings.TrimSpace(operation.Auth.Name) == "" {
		return fmt.Errorf("operation %q requires an auth field name", name)
	}
	if operation.Framing != nil && strings.ContainsAny(operation.Framing.EventName, "\r\n") {
		return fmt.Errorf("operation %q has an invalid SSE event name", name)
	}
	if framing := operation.Framing; framing != nil && framing.IdleMillis != 0 {
		if (operation.Transport != SSE && operation.Transport != NDJSON) || framing.IdleMillis < 0 || framing.IdleMillis > MaxStreamIdleMillis {
			return fmt.Errorf("operation %q idleMillis requires an HTTP stream and must be between 1 and %d", name, MaxStreamIdleMillis)
		}
	}
	if framing := operation.Framing; framing != nil && framing.EventNamePath != "" {
		if operation.Transport != SSE || framing.EventName != "" {
			return fmt.Errorf("operation %q must select one SSE event name source", name)
		}
		if _, err := parsePointer(framing.EventNamePath); err != nil {
			return fmt.Errorf("operation %q has an invalid event name pointer: %w", name, err)
		}
	}
	return nil
}

func checkOperationHeaders(name string, operation Operation) error {
	for key, value := range operation.Headers {
		if strings.ContainsAny(key+value, "\r\n") || strings.Contains(key, ":") {
			return fmt.Errorf("operation %q has invalid HTTP headers", name)
		}
	}
	if strings.ContainsAny(operation.Auth.Name+operation.Auth.Prefix, "\r\n") {
		return fmt.Errorf("operation %q has invalid credential injection", name)
	}
	return nil
}

// Identity returns the immutable revision's semantic wire identity.
func (compiled *Compiled) Identity() Identity { return compiled.identity }

// Hash identifies the normalized definition including samples and metadata.
func (compiled *Compiled) Hash() string { return compiled.hash }

// ExecutionHash distinguishes an operation's request programs within the same
// pinned package revision. Ordinary revisions use their complete package hash.
func (compiled *Compiled) ExecutionHash() string {
	if compiled.executionHash != "" {
		return compiled.executionHash
	}
	return compiled.hash
}

// ResourceLimits returns the immutable revision's bounded execution contract.
func (compiled *Compiled) ResourceLimits() Limits { return compiled.limits }

// SamplesHash identifies the exact offline fixture collection.
func (compiled *Compiled) SamplesHash() string { return compiled.samplesHash }

// Operations copies compiled transport metadata without reparsing expressions
// or fixtures. Transport overrides apply to the copy; input validation always
// uses the named operation's compiled schema.
func (compiled *Compiled) Operations() map[string]Operation {
	operations := make(map[string]Operation, len(compiled.operations))
	for name := range compiled.operations {
		operations[name], _ = compiled.Operation(name)
	}
	return operations
}

// OperationRoute exposes only immutable routing fields. Iteration never copies
// schemas, task expressions or mutable transport metadata for rejected choices.
type OperationRoute struct {
	Method, Path, Kind string
	Transport          Transport
}

func (compiled *Compiled) OperationRoutes() func(func(string, OperationRoute) bool) {
	return func(yield func(string, OperationRoute) bool) {
		for name, operation := range compiled.operations {
			if !yield(name, OperationRoute{operation.Method, operation.Path, operation.Kind, operation.Transport}) {
				return
			}
		}
	}
}

// SpecName returns the authored display name of the compiled protocol package
// without decompressing or decoding the archived package JSON.
func (compiled *Compiled) SpecName() string { return compiled.specName }

// HasPathParams reports whether any compiled operation path uses `{param}` templates.
func (compiled *Compiled) HasPathParams() bool { return compiled.hasPathParams }

// HasJobControlOperations reports whether any compiled operation handles async job control.
func (compiled *Compiled) HasJobControlOperations() bool { return compiled.hasJobControl }

// HasSessionOperations reports whether any compiled operation handles WebSocket sessions.
func (compiled *Compiled) HasSessionOperations() bool { return compiled.hasSessionOp }

// OperationReadOnly returns a shallow read-only copy of the compiled operation
// without cloning nested maps/schemas. Callers must not mutate nested fields.
func (compiled *Compiled) OperationReadOnly(name string) (Operation, bool) {
	operation, exists := compiled.operations[name]
	return operation, exists
}

// Operation copies only the selected operation; callers own every mutable field.
func (compiled *Compiled) Operation(name string) (Operation, bool) {
	operation, exists := compiled.operations[name]
	if !exists {
		return Operation{}, false
	}
	operation.Headers, operation.Query = maps.Clone(operation.Headers), maps.Clone(operation.Query)
	if operation.Input != nil {
		var input ValueSchema
		value, _ := EncodeValue(operation.Input)
		_ = value.Decode(&input)
		operation.Input = &input
	}
	if operation.Framing != nil {
		framing := *operation.Framing
		framing.Done = append([]string(nil), framing.Done...)
		operation.Framing = &framing
	}
	if operation.Task != nil {
		task := *operation.Task
		// Deep copy expressions so callers cannot mutate the pinned revision.
		value, _ := EncodeValue(task)
		_ = value.Decode(&task)
		operation.Task = &task
	}
	if operation.Models != nil {
		var discovery ModelDiscovery
		value, _ := EncodeValue(operation.Models)
		_ = value.Decode(&discovery)
		operation.Models = &discovery
	}
	if operation.Session != nil {
		session := *operation.Session
		session.QueryFields = append([]string(nil), session.QueryFields...)
		session.HeaderFields = append([]string(nil), session.HeaderFields...)
		if session.InputMedia != nil {
			media := *session.InputMedia
			session.InputMedia = &media
		}
		if session.OutputMedia != nil {
			media := *session.OutputMedia
			session.OutputMedia = &media
		}
		operation.Session = &session
	}
	return operation, true
}

// Supports reports whether this revision implements an independent direction.
func (compiled *Compiled) Supports(direction Direction) bool {
	_, exists := compiled.mappings[direction]
	return exists
}

// Capabilities returns a copy of a direction's declared semantic features.
func (compiled *Compiled) Capabilities(direction Direction) CapabilitySet {
	result := CapabilitySet{}
	for capability, supported := range compiled.mappings[direction].capabilities {
		result[capability] = supported
	}
	return result
}

// Execute evaluates a compiled mapping with finite resources and structured
// diagnostics. It neither performs I/O nor silently invents missing fields.
func (compiled *Compiled) Execute(ctx context.Context, direction Direction, input Value, options EvaluationContext) (Value, []ConversionIssue) {
	output, err := compiled.executeMapping(ctx, direction, input, options)
	if err == nil {
		return output, nil
	}
	var conversion *ConversionError
	if errors.As(err, &conversion) {
		return Value{}, conversion.Issues
	}
	code := ExecutionCancelled
	if errors.Is(err, context.DeadlineExceeded) {
		code = ExecutionTimeout
	}
	return Value{}, []ConversionIssue{{Code: code, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "evaluate", Path: "/", Reason: err.Error()}}
}

// mappingError shares the diagnostic path and original cause chain with
// the typed request boundary.
func (compiled *Compiled) mappingError(direction Direction, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	err = resourceIssue(err, compiled.identity, direction, "evaluate")
	var conversion *ConversionError
	if errors.As(err, &conversion) {
		return err
	}
	var classified interface {
		error
		issue(Identity, Direction) ConversionIssue
	}
	if errors.As(err, &classified) {
		return &ConversionError{Cause: err, Issues: []ConversionIssue{classified.issue(compiled.identity, direction)}}
	}
	code := InvalidInput
	if direction == DecodeResponse || direction == DecodeEvent {
		code = UpstreamContractViolation
	}
	return &ConversionError{Cause: err, Issues: []ConversionIssue{{Code: code, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "evaluate", Path: mappingErrorPath("/directions/"+string(direction), err), Reason: err.Error(), Suggestion: "Correct the input or declared mapping and verify the revision again."}}}
}

// executeMapping retains causes for runtime consumers; Execute exposes diagnostics
// for authoring callers whose API returns a report instead of a Go error.
func (compiled *Compiled) executeMapping(ctx context.Context, direction Direction, input Value, options EvaluationContext) (result Value, err error) {
	options, transaction, err := compiled.beginPackageTransaction(direction, options)
	if err != nil {
		return Value{}, compiled.mappingError(direction, err)
	}
	defer func() { transaction.finish(err) }()
	fail := func(err error) (Value, error) { return Value{}, compiled.mappingError(direction, err) }
	mapping, exists := compiled.mappings[direction]
	if !exists {
		return Value{}, compiled.rejectMissingMapping(ctx, direction)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	inputLimits, outputLimits, workLimits := compiled.mappingLimits(ctx, direction)
	if isPackageDecodeDirection(direction) {
		options = options.withInputView(input)
	}
	if err := options.inputView.checkResources(ctx, input, inputLimits, "mapping_input"); err != nil {
		return fail(err)
	}
	if err := mapping.input.validate(input, "/input", inputLimits); err != nil {
		return fail(err)
	}
	contextValue, err := EncodeValue(options.Values)
	if err != nil {
		return fail(err)
	}
	state := evaluation{ctx: ctx, input: input, root: input, context: contextValue, inputView: options.inputView, runtime: bindEvaluationRuntime(compiled, direction, options), streamSlots: options.packageTransaction.values(), streamTransaction: options.packageTransaction, budget: &evaluationBudget{limits: workLimits, stepLimit: compiled.limits.Nodes}}
	var packageState *packageExecution

	if isPackageDecodeDirection(direction) {
		state.objectReader = state.inputView.objectReader()
	}
	packageState, err = compiled.preparePackageExecution(direction, state, inputLimits, options)
	if err != nil {
		return fail(err)
	}
	state.valueReader = packageState.reader
	state.capture = compiled.newNativeCapture(direction, options)
	state.native = compiled.newNativeEvaluation(ctx, direction, options)

	var pending pendingWireEmission
	if isPackageDecodeDirection(direction) {
		pending.output, err = mapping.executable.executeRoot(0, state)
	} else {
		meter := valueTokenMeter{limits: outputLimits, domain: "mapping_output"}
		pending, err = buildCheckedWireEmission(mapping, state, &meter, compiled.wireOutputSchema(direction), Value{})
	}
	if err != nil {
		return fail(err)
	}
	if err := options.packageTransaction.resolveDispositions(); err != nil {
		return fail(err)
	}
	output, err := pending.materializeBounded(ctx, Value{}, outputLimits)
	if err != nil {
		return fail(err)
	}
	if output.IsZero() {
		return fail(fmt.Errorf("mapping omitted its entire output"))
	}
	if err := pending.checkMappingOutput(output, outputLimits); err != nil {
		return fail(err)
	}
	if err := mapping.output.validate(output, "/output", outputLimits); err != nil {
		return fail(err)
	}
	if packageState != nil {
		if err := compiled.finishWrittenPackage(ctx, direction, output, outputLimits, pending.parts.wireProof(outputLimits)); err != nil {
			return fail(err)
		}
	}
	if err := options.packageTransaction.stage(state, true); err != nil {
		return fail(err)
	}
	return output, nil
}

func definitionIssues(identity Identity, path string, err error) []ConversionIssue {
	return []ConversionIssue{{Code: InvalidDefinition, Severity: SeverityError, Protocol: identity, Stage: "compile", Path: mappingErrorPath(path, err), Reason: err.Error(), Suggestion: "Correct the definition at this location before verification."}}
}

// --- compilation_cache.go ---

type compilationKey struct {
	version  string
	limits   Limits
	features [32]byte
	source   [32]byte
}

type compilationFlight struct {
	done     chan struct{}
	compiled *Compiled
	issues   []ConversionIssue
}

type compilationCache struct {
	mu      sync.Mutex
	entries map[compilationKey]weak.Pointer[Compiled]
	flights map[compilationKey]*compilationFlight
	// Only exact embedded package bytes can pin a graph, at most one per ID.
	// The complete admission key must still match when reading a pinned graph.
	presets map[string]presetCompilation
}

var processCompilations = compilationCache{
	entries: make(map[compilationKey]weak.Pointer[Compiled]),
	flights: make(map[compilationKey]*compilationFlight),
	presets: make(map[string]presetCompilation),
}

func (compiler *Compiler) compilationKey(raw []byte) compilationKey {
	return compiler.compilationKeyForDigest(sha256.Sum256(raw))
}

func (compiler *Compiler) compilationKeyForDigest(digest [32]byte) compilationKey {
	return compilationKey{version: CompilerVersion, limits: compiler.limits, features: compiler.featureHash, source: digest}
}

func (cache *compilationCache) compile(key compilationKey, build func() (*Compiled, []ConversionIssue)) (*Compiled, []ConversionIssue) {
	cache.mu.Lock()
	for id, preset := range cache.presets {
		if preset.key == key && isEmbeddedPreset(id, key, preset.compiled) {
			cache.mu.Unlock()
			return preset.compiled, nil
		}
	}
	if compiled := cache.entries[key].Value(); compiled != nil {
		cache.mu.Unlock()
		return compiled, nil
	}
	if flight := cache.flights[key]; flight != nil {
		cache.mu.Unlock()
		<-flight.done
		if flight.compiled == nil && len(flight.issues) == 0 {
			return cache.compile(key, build)
		}
		return flight.compiled, append([]ConversionIssue(nil), flight.issues...)
	}
	flight := &compilationFlight{done: make(chan struct{})}
	cache.flights[key] = flight
	cache.mu.Unlock()
	// A panic must not strand waiters or permanently poison the key. The leader
	// still panics; followers retry instead of receiving a false success.
	defer func() {
		cache.mu.Lock()
		delete(cache.flights, key)
		close(flight.done)
		cache.mu.Unlock()
	}()
	compiled, issues := build()
	cache.mu.Lock()
	flight.compiled, flight.issues = compiled, append([]ConversionIssue(nil), issues...)
	if compiled != nil && len(issues) == 0 {
		pointer := weak.Make(compiled)
		cache.entries[key] = pointer
		// Neither this argument nor the cleanup closure retains compiled. The
		// identity check protects a replacement from a late old cleanup.
		runtime.AddCleanup(compiled, func(entry compilationCleanup) {
			entry.cache.mu.Lock()
			defer entry.cache.mu.Unlock()
			if entry.cache.entries[entry.key] == entry.pointer {
				delete(entry.cache.entries, entry.key)
			}
		}, compilationCleanup{cache, key, pointer})
	}
	cache.mu.Unlock()
	return compiled, issues
}

type compilationCleanup struct {
	cache   *compilationCache
	key     compilationKey
	pointer weak.Pointer[Compiled]
}

type presetCompilation struct {
	key      compilationKey
	compiled *Compiled
}

// Embed here as well as in builtin so the cache can authenticate source bytes
// without importing builtin (which depends on protocol) or trusting a caller.
//
//go:embed builtin/packages/*/spec.json builtin/packages/*/mapping.json
var embeddedPresetSources embed.FS

// EmbeddedPresetSources returns the shipped package sources under
// builtin/packages. Package builtin reads this copy instead of embedding the
// same bytes again.
func EmbeddedPresetSources() embed.FS {
	return embeddedPresetSources
}

type embeddedPresetSource struct {
	folder string
	hash   [32]byte
}

var embeddedPresets = sync.OnceValue(func() map[string]embeddedPresetSource {
	presets := make(map[string]embeddedPresetSource)
	entries, _ := embeddedPresetSources.ReadDir("builtin/packages")
	for _, entry := range entries {
		folder := entry.Name()
		spec, err := embeddedPresetSources.ReadFile("builtin/packages/" + folder + "/spec.json")
		if err != nil {
			continue
		}
		definition, err := ParseValue(spec)
		if err != nil || !definition.IsObject() {
			continue
		}
		identity, err := scanObjectMember(definition, "id")
		var id string
		if err != nil || identity.Decode(&id) != nil || !IsPresetProtocolID(id) {
			continue
		}
		digest, err := embeddedPresetHash(folder, spec)
		if err == nil {
			presets[id] = embeddedPresetSource{folder: folder, hash: digest}
		}
	}
	return presets
})

func embeddedPresetHash(folder string, spec []byte) ([32]byte, error) {
	var digest [32]byte
	mapping, err := embeddedPresetSources.Open("builtin/packages/" + folder + "/mapping.json")
	if err != nil {
		return digest, err
	}
	defer mapping.Close()
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, `{"schemaVersion":%d,"spec":`, ProtocolPackageSchemaVersion)
	_, _ = hash.Write(spec)
	_, _ = io.WriteString(hash, `,"mapping":`)
	if _, err := io.Copy(hash, mapping); err != nil {
		return digest, err
	}
	_, _ = io.WriteString(hash, "}")
	hash.Sum(digest[:0])
	return digest, nil
}

func embeddedPresetPackage(name string) (Value, error) {
	spec, err := embeddedPresetSources.ReadFile("builtin/packages/" + name + "/spec.json")
	if err != nil {
		return Value{}, err
	}
	mapping, err := embeddedPresetSources.ReadFile("builtin/packages/" + name + "/mapping.json")
	if err != nil {
		return Value{}, err
	}
	// Identical to builtin.Packages and CompileSources; do not normalize JSON.
	return ParseValue([]byte(fmt.Sprintf(`{"schemaVersion":%d,"spec":%s,"mapping":%s}`, ProtocolPackageSchemaVersion, spec, mapping)))
}

func isEmbeddedPreset(id string, key compilationKey, compiled *Compiled) bool {
	expected, exists := embeddedPresets()[id]
	return exists && compiled != nil && compiled.identity.DefinitionID == id && key.source == expected.hash
}

func (cache *compilationCache) admitPreset(id string, key compilationKey, compiled *Compiled) {
	if !isEmbeddedPreset(id, key, compiled) {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.presets[id].compiled == nil {
		cache.presets[id] = presetCompilation{key: key, compiled: compiled}
	}
}

// --- compilation_session.go ---

type CompilationSession struct {
	mu          sync.Mutex
	service     *Service
	presets     map[string]sessionCompilation
	unavailable map[string]unavailableCompilation
	migrations  map[Value]sessionMigration
	isClosed    bool
}

type unavailableCompilation struct {
	hash string
	err  error
}

type sessionMigration struct {
	value   Value
	receipt *PackageMigration
	err     error
}

type sessionCompilation struct {
	source   Value
	compiled *Compiled
}

// NewCompilationSession pins this service's compiler until one publication.
func (service *Service) NewCompilationSession() *CompilationSession {
	return &CompilationSession{service: service, presets: make(map[string]sessionCompilation), unavailable: make(map[string]unavailableCompilation), migrations: make(map[Value]sessionMigration)}
}

func (session *CompilationSession) MigratePackage(value Value) (Value, *PackageMigration, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.isClosed {
		return Value{}, nil, fmt.Errorf("compilation session is closed")
	}
	if result, exists := session.migrations[value]; exists {
		return result.value, result.receipt, result.err
	}
	target, receipt, err := session.service.compiler.MigratePackage(value)
	if receipt != nil || err != nil {
		session.migrations[value] = sessionMigration{value: target, receipt: receipt, err: err}
	}
	return target, receipt, err
}

func (session *CompilationSession) MigrateDraft(ctx context.Context, draft Draft) (Draft, error) {
	value, receipt, err := session.MigratePackage(draft.Definition)
	if err != nil {
		return Draft{}, err
	}
	if receipt == nil {
		return Draft{}, draftInputError("/schemaVersion", fmt.Errorf("stored draft is not an admitted DSL 2 migration source"))
	}
	canonical, err := makeProtocolDraft(draft.ProtocolID, draft.Definition)
	if err != nil {
		return Draft{}, err
	}
	if draft.Hash != canonical.Hash {
		session.mu.Lock()
		var repository LegacyRevisionRepository
		if !session.isClosed {
			repository, _ = session.service.repository.(LegacyRevisionRepository)
		}
		session.mu.Unlock()
		if repository == nil {
			return Draft{}, draftInputError("/schemaVersion", fmt.Errorf("stored draft does not match its content hash"))
		}
		versions, err := repository.LegacyProtocolCompilerVersions(ctx, draft.ProtocolID, draft.Hash)
		if err != nil {
			return Draft{}, err
		}
		legacy := Revision{ProtocolID: draft.ProtocolID, Hash: draft.Hash, Definition: draft.Definition}
		if !session.LegacyRevisionMatches(legacy, versions) {
			return Draft{}, draftInputError("/schemaVersion", fmt.Errorf("stored draft does not match its content hash"))
		}
	}
	compiled, issues := session.Compile(value)
	if err := IssuesError(issues); err != nil {
		return Draft{}, err
	}
	if compiled.Identity().DefinitionID != draft.ProtocolID {
		return Draft{}, draftInputError("/spec/id", fmt.Errorf("migrated identity does not match draft ID"))
	}
	migrated, err := makeProtocolDraft(draft.ProtocolID, value)
	if err != nil {
		return Draft{}, err
	}
	migrated.Migration, migrated.LegacyDefinition = receipt, draft.Definition
	return migrated, nil
}

func (session *CompilationSession) LegacyRevisionMatches(revision Revision, versions []string) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return !session.isClosed && session.service.compiler.LegacyRevisionMatches(revision, versions)
}

func (session *CompilationSession) RecordUnavailable(id, hash string, err error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.isClosed {
		return
	}
	if err == nil {
		delete(session.unavailable, id)
	} else {
		session.unavailable[id] = unavailableCompilation{hash: hash, err: err}
	}
}

// Compile validates exact source bytes through the process-wide weak cache.
// Only admitted preset sources are strongly retained by the session.
func (session *CompilationSession) Compile(value Value) (*Compiled, []ConversionIssue) {
	return session.compile(value, "")
}

// CompilePreset retains the first successful source per ID for this session.
// Process-lifetime pinning additionally requires the exact embedded source bytes;
// neither form of graph reuse grants verification or activation authority.
func (session *CompilationSession) CompilePreset(id string, value Value) (*Compiled, []ConversionIssue) {
	return session.compile(value, id)
}

func (session *CompilationSession) compile(value Value, presetID string) (*Compiled, []ConversionIssue) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.isClosed {
		return nil, []ConversionIssue{{Code: InvalidInput, Severity: SeverityError, Path: "/compilation", Reason: "compilation session is closed"}}
	}
	compiler := session.service.compiler
	compiled, issues := compiler.compilePackageValue(value)
	if compiled == nil {
		return nil, issues
	}
	_, hasAdmission := session.presets[presetID]
	if !hasAdmission && IsPresetProtocolID(presetID) && compiled.Identity().DefinitionID == presetID {
		session.presets[presetID] = sessionCompilation{source: value, compiled: compiled}
	}
	if presetID != "" {
		processCompilations.admitPreset(presetID, compiler.compilationKeyForDigest(hashValueChunks(value.raw)), compiled)
	}
	return compiled, nil
}

// ReloadAvailable rereads activations, source bytes and current verification
// evidence before atomic publication. The session ends even when loading fails.
func (session *CompilationSession) ReloadAvailable(ctx context.Context, requiredIDs ...string) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.isClosed {
		return fmt.Errorf("compilation session is closed")
	}
	defer session.close()
	return session.service.reload(ctx, true, session.presets, session.unavailable, requiredIDs...)
}

// Close releases retained sources and graphs. Published graphs remain
// owned by the registry snapshot; closing twice has no additional effect.
func (session *CompilationSession) Close() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.close()
}

func (session *CompilationSession) close() {
	session.presets = nil
	session.unavailable = nil
	session.migrations = nil
	session.service = nil
	session.isClosed = true
}
