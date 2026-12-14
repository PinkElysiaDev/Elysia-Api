package protocol

import (
	"fmt"
	"maps"
	"math/bits"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"
)

// --- expression_compile.go ---

type expressionCompileFacts struct {
	origin                              regionOrigin
	regionReads                         regionalReads
	region                              *compiledRegion
	outputPlan                          *compiledOutputPlan
	fields                              map[string]*compiledExpression
	fieldKeys                           []string
	items                               []*compiledExpression
	source, body, when, then, otherwise *compiledExpression
	cases                               map[string]*compiledExpression
	result                              JSONType
	schema                              *ValueSchema
	coreType                            reflect.Type
}

type compiledExpression struct {
	*expressionCompileFacts
	expressionOperands
	executionLimits *Limits
}

type expressionOperands struct {
	*expressionDetails
	op            string
	path          string
	pointer       []string
	from          string
	storageSlot   int
	value         Value
	literalText   string
	site          *documentExecutable
	sitePath      uint32
	isStreamIndex bool
	isRequired    bool
	requestField  uint8
}

func (expression *expressionOperands) diagnosticPath() string {
	if expression.site != nil {
		return expression.site.pathText(expression.sitePath)
	}
	return expression.path
}

type expressionDetails struct {
	keys            []string
	values          map[string]Value
	to              JSONType
	policy          string
	trackerName     string
	streamNamespace string
	operation       string
	nativeLocation  *nativeLocationPattern
	onConflict      *MergeConflictDiagnostic
	fieldCheck      *compiledObjectFieldCheck
	rejection       *declaredRejectionError
}

func (compiler *expressionCompiler) newCompiledExpression(op string) *compiledExpression {
	if len(compiler.expressionBatch) == cap(compiler.expressionBatch) {
		compiler.expressionBatch = make([]compiledExpression, 0, min(compileFactsBatch, compiler.limits.Nodes-compiler.nodes+1))
	}
	compiler.expressionBatch = append(compiler.expressionBatch, compiledExpression{expressionOperands: expressionOperands{op: op}})
	compiled := &compiler.expressionBatch[len(compiler.expressionBatch)-1]
	switch op {
	case "track_tool", "track_text", "track_array", "track_position", "project_range",
		"buffer_text", "buffer_array", "read_delivered_item", "resume_text", "resume_tool",
		"reject", "check_fields", "native_matches", "merge_deep", "from_entries", "integer",
		"project", "enum", "cast", "with_index", "recall", "merge", "check_links", "entries", "matches_charset":
		compiled.expressionDetails = &expressionDetails{}
	}
	return compiled
}

// isInputIdentity recognizes a compiled leaf, including an expanded reference.
// Root can refer to a different enclosing value inside a nested expression.
func (expression *compiledExpression) isInputIdentity() bool {
	return expression != nil && expression.op == "read" && expression.from == "input" && len(expression.pointer) == 0 && !expression.isRequired
}

type expressionCompiler struct {
	packageRegions         bool
	regionMigration        *packageRegionMigration
	nextRegion             int
	compiledExpressions    []*compiledExpression
	expressionBatch        []compiledExpression
	paths                  map[string]string
	compileFacts           []expressionCompileFacts
	streamDispositions     map[string]bool
	maximumDepth           int
	instances              map[referenceContext][]compiledReference
	independentReferences  map[string]bool
	independentExpressions map[*compiledExpression]bool
	limits                 Limits
	executionBounds        *Limits
	nodes                  int
	references             map[string]Expression
	resolving              map[string]bool
	used                   map[string]bool
	mappingReferences      map[string]Expression
	constraints            *wireConstraintCompiler
	schemaPlans            map[string]*wireSchemaPlan
	runtimePrograms        *documentProgramBuilder
}

const compileFactsBatch = 64

// Facts share short-lived batches; individual runtime instructions survive
// publication independently. Old batches remain owned by their live facts.
func (compiler *expressionCompiler) newCompileFacts(result JSONType) *expressionCompileFacts {
	if len(compiler.compileFacts) == cap(compiler.compileFacts) {
		compiler.compileFacts = make([]expressionCompileFacts, 0, min(compileFactsBatch, compiler.limits.Nodes-compiler.nodes+1))
	}
	compiler.compileFacts = append(compiler.compileFacts, expressionCompileFacts{result: result})
	return &compiler.compileFacts[len(compiler.compileFacts)-1]
}

func newExpressionCompiler(limits Limits, references map[string]Expression) *expressionCompiler {
	return &expressionCompiler{limits: limits, references: references, resolving: make(map[string]bool), used: make(map[string]bool)}
}

func (compiler *expressionCompiler) internPath(path string) string {
	if existing, hasPath := compiler.paths[path]; hasPath {
		return existing
	}
	if compiler.paths == nil {
		compiler.paths = make(map[string]string)
	}
	compiler.paths[path] = path
	return path
}

func releaseExpressionGraphs(expressions []*compiledExpression) {
	for _, expression := range expressions {
		expression.expressionCompileFacts = nil
	}
}

func (compiler *expressionCompiler) releaseGraph() {
	compiler.finalizeRuntimeExpressions()
	releaseExpressionGraphs(compiler.compiledExpressions)
	compiler.compiledExpressions = nil
	compiler.expressionBatch = nil
	compiler.compileFacts = nil
	compiler.paths = nil
}

func (compiler *expressionCompiler) finalizeRuntimeExpressions() {
	if compiler.runtimePrograms != nil {
		compiler.runtimePrograms.finish()
		compiler.runtimePrograms = nil
	}
}

type expressionScope struct {
	regions                regionScope
	canRequireDisposition  bool
	isWireContract         bool
	canReadNativeFrame     bool
	trackerChannels        map[string]bool
	walkCoreItem           reflect.Type
	streamPrimitiveUsed    *bool
	canUseStreamPrimitives bool
	input                  *ValueSchema
	root                   *ValueSchema
	item                   *ValueSchema
	coreInput              reflect.Type
	coreRoot               reflect.Type
	hasInputScope          bool
	coreItem               reflect.Type
	isIteration            bool
	isSingleVisit          bool
	isWalk                 bool
	wireCapture            bool
	canReadRuntime         bool
	canReadClientOutput    bool
	canReadEncodingState   bool
	canReadContinuation    bool
	canSelectCarrier       bool
	canReadOperation       bool
	canReadFrameUsage      bool
	canReadOutputStream    bool
	outputNamespaces       map[string]int
	canReadNative          bool
	bindings               map[string]expressionBinding
	stateSlots             map[string]expressionBinding
	streamIndexes          map[string]int
	canWriteStreamIndexes  bool
	bindingDepth           int
	indexes                map[string]int
	indexDepth             int
}

type expressionBinding struct {
	origin   regionOrigin
	reads    regionalReads
	slot     int
	result   JSONType
	schema   *ValueSchema
	coreType reflect.Type
}

func (compiler *expressionCompiler) compilePlan(expression Expression, path string, scope expressionScope, depth int) (*compiledOutputPlan, error) {
	compiled, err := compiler.compile(expression, path, scope, depth)
	if err != nil {
		return nil, err
	}
	plan, ok := compileOutputPlan(compiled)
	if !ok {
		return nil, fmt.Errorf("%s: expression has no compiled execution plan", path)
	}
	return plan, nil
}

func (compiler *expressionCompiler) compile(expression Expression, path string, scope expressionScope, depth int) (result *compiledExpression, err error) {
	defer func() { err = locateMappingError(path, err) }()
	compiler.nodes++
	compiler.maximumDepth = max(compiler.maximumDepth, depth)
	defLimits := definitionLimits(compiler.limits)
	if depth > compiler.limits.Depth || compiler.nodes > defLimits.Nodes {
		return nil, fmt.Errorf("%s exceeds expression depth or node limit (depth %d/%d, nodes %d/%d)", path, depth, compiler.limits.Depth, compiler.nodes, defLimits.Nodes)
	}
	operation := expressionOperationInfo[expression.Op]
	if operation == nil {
		return nil, fmt.Errorf("%s/op: unsupported mapping operation %q", path, expression.Op)
	}
	if err := checkExpressionFields(expression, *operation, path); err != nil {
		return nil, err
	}
	if err := compiler.checkRegionalDeclaration(expression, path); err != nil {
		return nil, err
	}
	if expression.Op == "ref" {
		return compiler.compileReference(expression.Ref, path, scope, depth)
	}
	compiled := compiler.newCompiledExpression(expression.Op)
	if compiler.executionBounds == nil {
		bounds := compiler.limits
		compiler.executionBounds = &bounds
	}
	compiled.executionLimits = compiler.executionBounds
	compiled.expressionCompileFacts = compiler.newCompileFacts(operation.Result)
	compiled.path, compiled.from, compiled.value = compiler.internPath(path), expression.From, expression.Value
	compiled.isRequired = expression.Required
	if expression.To != "" {
		compiled.to = expression.To
	}
	if expression.Policy != "" {
		compiled.policy = expression.Policy
	}
	if expression.Operation != "" {
		compiled.operation = expression.Operation
	}
	compiler.compiledExpressions = append(compiler.compiledExpressions, compiled)
	if scope.isWireContract && compiled.op == "check_usage" {
		return nil, fmt.Errorf("%s: core usage checks belong to Mapping, not an external wire contract", path)
	}
	if compiled.op == "is_carrier" && !scope.canSelectCarrier {
		return nil, fmt.Errorf("%s: carrier selection requires a source request mapping", path)
	}
	if expression.present.has("onConflict") || expression.OnConflict != nil {
		var err error
		compiled.onConflict, err = compileMergeConflictDiagnostic(expression.OnConflict, path+"/onConflict")
		if err != nil {
			return nil, err
		}
	}
	if compiled.op == "read" {
		pointer, err := parsePointer(expression.Path)
		if err != nil {
			return nil, fmt.Errorf("%s/path: %w", path, err)
		}
		compiled.pointer = pointer
		if compiled.from == "" {
			compiled.from = "input"
		}
		if !slices.Contains([]string{"input", "root", "item", "context", "binding", "runtime", "state"}, compiled.from) {
			return nil, fmt.Errorf("%s/from: unknown input scope", path)
		}
		if compiled.from == "item" && !scope.isIteration {
			return nil, fmt.Errorf("%s/from: item requires an array iteration", path)
		}
		schema, coreType := scope.input, scope.coreInput
		switch compiled.from {
		case "root":
			if scope.hasInputScope {
				schema, coreType = scope.root, scope.coreRoot
			} else if scope.root != nil {
				schema = scope.root
			}
		case "item":
			schema, coreType = scope.item, scope.coreItem
		case "context":
			schema, coreType = nil, nil
		case "state":
			if len(pointer) == 0 {
				return nil, fmt.Errorf("%s/path: state reads require a declared slot", path)
			}
			slot, exists := scope.stateSlots[pointer[0]]
			if !exists {
				return nil, fmt.Errorf("%s/path: state slot is not declared in this event direction", path)
			}
			compiled.storageSlot, schema, coreType = slot.slot, slot.schema, nil
			pointer, compiled.pointer = pointer[1:], pointer[1:]
		case "runtime":
			isContinuation := scope.canReadContinuation && len(pointer) == 2 && pointer[0] == "continuation" && pointer[1] == "tokens"
			isOutputPosition := scope.canReadOutputStream && len(pointer) == 2 && (pointer[0] == "stream" || pointer[0] == "emission" || pointer[0] == "delivered")
			isClientOutput := scope.canReadClientOutput && len(pointer) > 0 && pointer[0] == "clientOutput"
			isEncodingState := scope.canReadEncodingState && len(pointer) == 2 && pointer[0] == "encoding" && pointer[1] == "hasRendered"
			isFrameUsage := scope.canReadFrameUsage && len(pointer) >= 2 && pointer[0] == "frame" && pointer[1] == "usage"
			isOperation := scope.canReadOperation && len(pointer) == 2 && pointer[0] == "operation" && (pointer[1] == "id" || pointer[1] == "startedAt")
			if !scope.canReadRuntime && !isClientOutput && !isEncodingState && !isFrameUsage && !isOperation && !isContinuation && !isOutputPosition {
				return nil, fmt.Errorf("%s/from: runtime metadata requires a package mapping program or effect", path)
			}
			switch {
			case isEncodingState:
				compiled.result = BooleanType
			case isContinuation:
				compiled.result = ArrayType
			case isFrameUsage:
				if !validFrameUsagePointer(pointer[2:]) {
					return nil, fmt.Errorf("%s/path: frame usage exposes only declared numeric counters", path)
				}
				compiled.result = AnyType
			case len(pointer) > 0 && pointer[0] == "clientOutput":
				compiled.result = AnyType
			case len(pointer) > 0 && pointer[0] == "nativeFrame" && scope.canReadNativeFrame:
				compiled.result = AnyType
			case len(pointer) == 1 && pointer[0] == "interleavedThinking":
				compiled.result = BooleanType
			case len(pointer) == 2 && pointer[0] == "scope" && pointer[1] == "model":
				compiled.result = StringType
			case len(pointer) == 2 && pointer[0] == "operation" && pointer[1] == "id":
				compiled.result = StringType
			case len(pointer) == 2 && pointer[0] == "operation" && pointer[1] == "startedAt":
				compiled.result = IntegerType
			case len(pointer) == 2 && pointer[0] == "emission" && pointer[1] == "offset" && scope.canReadOutputStream:
				compiled.result = IntegerType
			case len(pointer) == 2 && pointer[0] == "delivered" && pointer[1] == "maxItemIndex" && scope.canReadOutputStream:
				compiled.result = IntegerType
			case len(pointer) == 2 && pointer[0] == "stream" && scope.canReadOutputStream:
				switch pointer[1] {
				case "responseId":
					compiled.result = StringType
				case "sequence":
					compiled.result = IntegerType
				case "started", "terminal":
					compiled.result = BooleanType
				default:
					return nil, fmt.Errorf("%s/path: unknown output stream field", path)
				}
			default:
				return nil, fmt.Errorf("%s/path: unknown runtime metadata field", path)
			}
			schema, coreType = nil, nil
			if isFrameUsage {
				coreType, pointer = reflect.TypeFor[Usage](), pointer[2:]
			}
		case "binding":
			binding, exists := scope.bindings[expression.Name]
			if !exists {
				return nil, fmt.Errorf("%s/name: binding is not declared in this scope", path)
			}
			compiled.storageSlot, schema = binding.slot, binding.schema
			coreType = binding.coreType
			if len(pointer) == 0 {
				compiled.result = binding.result
			}
		}
		hasName := expression.present.has("name")
		if compiled.from != "binding" && (expression.Name != "" || hasName) {
			return nil, fmt.Errorf("%s/name: name requires the binding scope", path)
		}
		fieldSchema, err := schemaAtPointer(schema, pointer)
		if err != nil {
			return nil, fmt.Errorf("%s/path: %w", path, err)
		}
		if fieldSchema != nil {
			compiled.result = fieldSchema.Type
			compiled.schema = fieldSchema
		}
		if coreType == reflect.TypeFor[Request]() && len(pointer) != 0 && (compiled.from == "input" || compiled.from == "root") {
			compiled.requestField = coreRequestFieldIndex(pointer[0])
		}
		compiled.coreType = coreTypeAtPointer(coreType, pointer)
		if compiler.packageRegions {
			compiled.origin, compiled.regionReads = scope.readRegion(compiled, expression.Name)
		}
	}
	if compiled.op == "literal" {
		compiled.result = valueType(expression.Value)
	}
	if compiled.op == "index" && (!scope.isIteration || scope.isSingleVisit) {
		return nil, fmt.Errorf("%s: index requires an array iteration", path)
	}
	if compiled.op == "recur" && !scope.isWalk {
		return nil, fmt.Errorf("%s: recur requires an enclosing walk body", path)
	}
	if (compiled.op == "capture_native" || compiled.op == "capture_source") && !scope.wireCapture {
		return nil, fmt.Errorf("%s: native capture requires a package wire decoder", path)
	}
	if (compiled.op == "replay_native" || compiled.op == "native_matches") && !scope.canReadNative {
		return nil, fmt.Errorf("%s: native target operations require a package encode program", path)
	}
	if compiled.op == "read_delivered_item" || compiled.op == "resume_text" || compiled.op == "resume_tool" {
		if !scope.canReadOutputStream || scope.canReadNativeFrame {
			return nil, fmt.Errorf("%s: delivered item access requires an event encoder, outside native observation", path)
		}
		if !definitionIdentifier.MatchString(expression.Namespace) {
			return nil, fmt.Errorf("%s/namespace: requires a fixed namespace identifier", path)
		}
		if _, exists := scope.outputNamespaces[expression.Namespace]; !exists {
			return nil, fmt.Errorf("%s/namespace: namespace is not declared by the final wire contract", path)
		}
		compiled.streamNamespace = expression.Namespace
	}
	if compiled.op == "require_disposition" {
		if !scope.canRequireDisposition || !compiler.streamDispositions[expression.Name] {
			return nil, fmt.Errorf("%s/name: requires a declared stream disposition in a target event program", path)
		}
		compiled.literalText = expression.Name
		*scope.streamPrimitiveUsed = true
	}
	if compiled.op == "resolve_item" || compiled.op == "track_text" || compiled.op == "track_array" || compiled.op == "track_position" || compiled.op == "project_range" || compiled.op == "track_tool" || compiled.op == "resume_text" || compiled.op == "resume_tool" || compiled.op == "buffer_text" || compiled.op == "buffer_array" {
		if !scope.canUseStreamPrimitives || !scope.canWriteStreamIndexes {
			return nil, fmt.Errorf("%s: stream primitives require an event program", path)
		}
		*scope.streamPrimitiveUsed = true
		if compiled.op == "track_text" || compiled.op == "track_array" || compiled.op == "track_position" || compiled.op == "project_range" || compiled.op == "track_tool" || compiled.op == "resume_text" || compiled.op == "resume_tool" || compiled.op == "buffer_text" || compiled.op == "buffer_array" {
			if !definitionIdentifier.MatchString(expression.Name) {
				return nil, fmt.Errorf("%s/name: expected a fixed tracker channel identifier", path)
			}
			channel := compiled.op + ":" + expression.Name
			if compiled.op == "project_range" {
				channel = "track_position:" + expression.Name
			} else if compiled.op == "resume_text" {
				channel = "track_text:" + expression.Name
			} else if compiled.op == "resume_tool" {
				channel = "track_tool:" + expression.Name
			}
			if !scope.trackerChannels[channel] && len(scope.trackerChannels) >= streamTrackersPerItem {
				return nil, fmt.Errorf("%s/name: stream programs support at most %d fixed tracker channels", path, streamTrackersPerItem)
			}
			scope.trackerChannels[channel] = true
			compiled.trackerName = expression.Name
		}
	}
	if compiled.op == "index_values" {
		slot, exists := scope.streamIndexes[expression.Name]
		if !exists {
			return nil, fmt.Errorf("%s/name: index_values requires a declared persistent index", path)
		}
		compiled.storageSlot, compiled.isStreamIndex = slot, true
	}
	if compiled.op == "remember" || compiled.op == "recall" || compiled.op == "forget" || compiled.op == "index_size" {
		slot, exists := scope.indexes[expression.Name]
		if !exists {
			if compiled.op == "forget" {
				return nil, fmt.Errorf("%s/name: %s requires a lexical index", path, compiled.op)
			}
			slot, exists = scope.streamIndexes[expression.Name]
			if !exists {
				return nil, fmt.Errorf("%s/name: index is not declared in this scope", path)
			}
			if compiled.op == "remember" && !scope.canWriteStreamIndexes {
				return nil, fmt.Errorf("%s/name: persistent index writes require the event program", path)
			}
			compiled.isStreamIndex = true
		}
		compiled.storageSlot = slot
	}
	if expression.Source != nil {
		child, err := compiler.compile(*expression.Source, path+"/source", scope, depth+1)
		if err != nil {
			return nil, err
		}
		compiled.source = child
	}
	if compiled.op == "recur" && scope.walkCoreItem != nil && coreArrayElement(compiled.source.coreType) != scope.walkCoreItem {
		return nil, fmt.Errorf("%s/source: typed visit recursion requires an original array of the same core type", path)
	}
	childScope := scope
	if compiler.packageRegions {
		if err := compiler.bindExpressionRegion(compiled, expression, scope, &childScope); err != nil {
			return nil, err
		}
	}
	if compiled.op == "with_input" {
		if !scope.hasInputScope {
			childScope.coreRoot = scope.coreInput
			if childScope.root == nil {
				childScope.root = scope.input
			}
			childScope.hasInputScope = true
		}
		childScope.input, childScope.coreInput = compiled.source.schema, compiled.source.coreType
	}
	if compiled.op == "with_index" {
		if !definitionIdentifier.MatchString(expression.Name) {
			return nil, fmt.Errorf("%s/name: expected an index identifier", path)
		}
		compiled.storageSlot = scope.indexDepth
		childScope.indexDepth++
		childScope.indexes = make(map[string]int, len(scope.indexes)+1)
		for name, slot := range scope.indexes {
			childScope.indexes[name] = slot
		}
		childScope.indexes[expression.Name] = compiled.storageSlot
	}
	if compiled.op == "walk" || compiled.op == "visit" {
		childScope.isWalk = true
		childScope.walkCoreItem = nil
	}
	if compiled.op == "visit" {
		childScope.isIteration, childScope.item, childScope.coreItem = true, compiled.source.schema, compiled.source.coreType
		childScope.walkCoreItem = compiled.source.coreType
		childScope.isSingleVisit = true
	}
	if compiled.op == "let" {
		if !definitionIdentifier.MatchString(expression.Name) {
			return nil, fmt.Errorf("%s/name: expected a binding identifier", path)
		}
		compiled.storageSlot = scope.bindingDepth
		childScope.bindingDepth++
		childScope.bindings = make(map[string]expressionBinding, len(scope.bindings)+1)
		for name, binding := range scope.bindings {
			childScope.bindings[name] = binding
		}
		childScope.bindings[expression.Name] = expressionBinding{slot: compiled.storageSlot, result: compiled.source.result, schema: compiled.source.schema, coreType: compiled.source.coreType, origin: compiled.source.origin, reads: compiled.source.regionReads}
	}
	if slices.Contains([]string{"map", "flatmap", "filter", "walk", "group_runs"}, compiled.op) {
		if !isAssignable(compiled.source.result, ArrayType) {
			return nil, fmt.Errorf("%s/source must produce an array", path)
		}
		childScope.isIteration = true
		childScope.isSingleVisit = false
		childScope.item = nil
		childScope.coreItem = nil
		if compiled.op != "walk" || compiler.packageRegions && childScope.regions.kind == coreRegion {
			childScope.coreItem = coreArrayElement(compiled.source.coreType)
		}
		if expression.Source.Op == "read" || compiled.source.op == "keys" {
			arraySchema := compiled.source.schema
			if arraySchema != nil {
				childScope.item = arraySchema.Items
			}
		}
	}
	children := []struct {
		name   string
		input  *Expression
		output **compiledExpression
	}{{"body", expression.Body, &compiled.body}, {"when", expression.When, &compiled.when}, {"then", expression.Then, &compiled.then}, {"otherwise", expression.Otherwise, &compiled.otherwise}}
	for _, child := range children {
		if child.input == nil {
			continue
		}
		value, err := compiler.compile(*child.input, path+"/"+child.name, childScope, depth+1)
		if err != nil {
			return nil, err
		}
		*child.output = value
		if compiler.packageRegions && compiled.op == "if" && child.name == "when" {
			childScope.regions.addGuard(value)
		}
	}
	if len(expression.Fields) != 0 {
		compiled.fields = make(map[string]*compiledExpression, len(expression.Fields))
	}
	compiled.fieldKeys = sortedKeys(expression.Fields)
	for _, key := range compiled.fieldKeys {
		child, err := compiler.compile(expression.Fields[key], path+"/fields/"+escapePointer(key), scope, depth+1)
		if err != nil {
			return nil, err
		}
		compiled.fields[key] = child
	}
	for index, item := range expression.Items {
		child, err := compiler.compile(item, fmt.Sprintf("%s/items/%d", path, index), scope, depth+1)
		if err != nil {
			return nil, err
		}
		compiled.items = append(compiled.items, child)
	}
	if len(expression.Cases) != 0 {
		compiled.cases = make(map[string]*compiledExpression, len(expression.Cases))
	}
	for _, key := range sortedKeys(expression.Cases) {
		child, err := compiler.compile(expression.Cases[key], path+"/cases/"+escapePointer(key), childScope, depth+1)
		if err != nil {
			return nil, err
		}
		compiled.cases[key] = child
	}
	if len(expression.Values) != 0 {
		compiled.values = make(map[string]Value, len(expression.Values))
	}
	for key, value := range expression.Values {
		compiled.values[key] = value
	}
	if err := checkCompiledExpression(compiled, expression); err != nil {
		return nil, err
	}
	if compiler.packageRegions {
		compiled.collectRegionReads()
	}
	compiled.inheritCoreType()
	return compiled, nil
}

func checkCompiledExpression(expression *compiledExpression, source Expression) error {
	fail := func(reason string) error { return fmt.Errorf("%s: %s", expression.path, reason) }
	if expression.when != nil && !isAssignable(expression.when.result, BooleanType) {
		return fail("condition must produce a boolean")
	}
	switch expression.op {
	case "check_links":
		if !isAssignable(expression.source.result, ArrayType) || !slices.Contains([]string{"key", "unique_group", "fifo_group"}, expression.policy) {
			return fail("check_links requires an ordered record array and key, unique_group or fifo_group policy")
		}
	case "check_usage":
		if !isAssignable(expression.source.result, ObjectType) && expression.source.result != NullType {
			return fail("check_usage requires a core usage object or null")
		}
		expression.result, expression.schema, expression.coreType = expression.source.result, expression.source.schema, expression.source.coreType
	case "read_delivered_item":
		if !isAssignable(expression.source.result, StringType) {
			return fail("read_delivered_item requires a string wire identity")
		}
	case "pointer_join":
		if !isAssignable(expression.source.result, StringType) {
			return fail("pointer_join requires a string pointer prefix")
		}
		for _, item := range expression.items {
			if !isAssignable(item.result, StringType) {
				return fail("pointer_join segments must be strings")
			}
		}
	case "resume_text", "resume_tool":
		if !isAssignable(expression.source.result, StringType) || !isAssignable(expression.body.result, StringType) {
			return fail(expression.op + " requires string tracker and wire identities")
		}
	case "track_tool":
		if !isAssignable(expression.source.result, StringType) || !isAssignable(expression.body.result, ObjectType) {
			return fail("track_tool requires a string key and an observation object")
		}
	case "buffer_text", "buffer_array":
		if err := compileBufferOperation(expression); err != nil {
			return fail(err.Error())
		}
	case "track_text":
		if !isAssignable(expression.source.result, StringType) || !isAssignable(expression.body.result, StringType) || !slices.Contains([]string{"delta", "snapshot"}, expression.policy) {
			return fail("track_text requires a string key, text body and explicit delta or snapshot policy")
		}
	case "track_array":
		if !isAssignable(expression.source.result, StringType) || !isAssignable(expression.body.result, ArrayType) || !slices.Contains([]string{"delta", "snapshot"}, expression.policy) {
			return fail("track_array requires a string key, array body and explicit delta or snapshot policy")
		}
	case "require_disposition":
		if !isAssignable(expression.source.result, StringType) {
			return fail("require_disposition requires a diagnostic path string")
		}
	case "track_position":
		if !isAssignable(expression.source.result, StringType) || !isAssignable(expression.body.result, IntegerType) {
			return fail("track_position requires a string key and an integer length")
		}
	case "project_range":
		if !isAssignable(expression.source.result, StringType) || !isAssignable(expression.body.result, ObjectType) {
			return fail("project_range requires a string key and a range object")
		}
	case "resolve_item":
		if !isAssignable(expression.source.result, ObjectType) {
			return fail("resolve_item requires an identity object")
		}
	case "reject":
		if source.Diagnostic == nil || strings.TrimSpace(source.Reason) == "" {
			return fail("reject requires a static diagnostic and reason")
		}
		hasPath := source.Path != "" || source.present.has("path")
		if hasPath == (expression.source != nil) {
			return fail("reject requires exactly one of path or source")
		}
		if expression.source != nil && !isAssignable(expression.source.result, StringType) {
			return fail("reject source must produce a diagnostic pointer string")
		}
		if source.Diagnostic.Path != "" {
			return fail("reject uses path on the expression, not inside diagnostic")
		}
		diagnostic := *source.Diagnostic
		diagnostic.Path = source.Path
		if err := validateBoundaryDiagnostic(diagnostic, expression.path+"/diagnostic"); err != nil {
			return err
		}
		expression.rejection = &declaredRejectionError{diagnostic: diagnostic, reason: source.Reason}
	case "check_fields":
		if !isAssignable(expression.source.result, ObjectType) {
			return fail("check_fields requires an object source")
		}
		var err error
		expression.fieldCheck, err = compileObjectFieldCheck(source, expression.path)
		if err != nil {
			return err
		}
	case "replay_native", "native_matches":
		if !isAssignable(expression.source.result, ObjectType) {
			return fail("native source must produce an object")
		}
		originalType := reflect.TypeFor[Native]()
		if expression.op == "native_matches" {
			originalType = reflect.TypeFor[Provenance]()
		}
		if expression.source.coreType != originalType {
			return fail("native target source requires an unchanged core " + originalType.Name() + " read")
		}
		if expression.op == "native_matches" {
			if expression.operation != "array_item" && expression.operation != "array_item_field" {
				return fail("native_matches requires array_item or array_item_field operation")
			}
			if (expression.operation == "array_item_field") != (source.Name != "") {
				return fail("native_matches name is required only for array_item_field")
			}
			if _, err := parsePointer(source.Path); err != nil {
				return fail("native_matches path must be a parent JSON pointer")
			}
			expression.nativeLocation = &nativeLocationPattern{prefix: source.Path + "/"}
			if expression.operation == "array_item_field" {
				expression.nativeLocation.suffix = "/" + escapePointer(source.Name)
			}
		}
	case "capture_native", "capture_source", "is_carrier":
		if expression.source.op != "read" || !slices.Contains([]string{"input", "root", "item", "binding"}, expression.source.from) {
			return fail("native capture requires a read from the original wire")
		}
	case "let", "remember", "visit", "with_input":
		expression.result, expression.schema = expression.body.result, expression.body.schema
	case "with_index":
		if source.KeyMode != "raw_json" || !slices.Contains([]string{"last", "first", "reject"}, expression.policy) {
			return fail("with_index requires raw_json keys and last, first or reject duplicate policy")
		}
		expression.result, expression.schema = expression.body.result, expression.body.schema
	case "recall":
		if !slices.Contains([]string{"omit", "reject"}, expression.policy) {
			return fail("recall requires omit or reject missing-key policy")
		}
	case "recur":
		if !isAssignable(expression.source.result, ArrayType) {
			return fail("recur source must produce an array")
		}
	case "strip_prefix", "trim_prefix":
		prefix, err := readString(expression.value)
		if err != nil || prefix == "" || !isAssignable(expression.source.result, StringType) {
			return fail(expression.op + " requires a nonempty literal string prefix and a string source")
		}
		expression.literalText = prefix
	case "has_prefix", "contains", "matches_charset":
		text, err := readString(expression.value)
		if err != nil || !isAssignable(expression.source.result, StringType) {
			return fail(expression.op + " requires a literal string and a string source")
		}
		if expression.op == "matches_charset" {
			for _, character := range text {
				expression.keys = append(expression.keys, string(character))
			}
			slices.Sort(expression.keys)
			expression.keys = slices.Compact(expression.keys)
		} else {
			expression.literalText = text
		}
	case "lower", "quote_string", "has_control", "utf16_length":
		if !isAssignable(expression.source.result, StringType) {
			return fail(expression.op + " source must produce a string")
		}
	case "split_data_uri":
		if !isAssignable(expression.source.result, StringType) {
			return fail("split_data_uri source must produce a string")
		}
	case "choose", "enum":
		if !isAssignable(expression.source.result, StringType) {
			return fail("type/enum discriminator must be a string")
		}
		if expression.source.schema != nil && expression.otherwise == nil {
			for _, value := range expression.source.schema.Enum {
				var name string
				if err := value.Decode(&name); err != nil {
					return fail("discriminator enum must contain strings")
				}
				var hasBranch bool
				if expression.op == "choose" {
					_, hasBranch = expression.cases[name]
				} else {
					_, hasBranch = expression.values[name]
				}
				if !hasBranch {
					return fail("declared discriminator value has no branch: " + name)
				}
			}
		}
	case "flatmap":
		if !isAssignable(expression.body.result, ArrayType) {
			return fail("flatmap body must produce an array")
		}
	case "equal_text":
		if len(expression.items) != 2 {
			return fail("equal_text requires exactly two operands")
		}
		for _, item := range expression.items {
			if !isAssignable(item.result, StringType) && !isAssignable(item.result, ArrayType) {
				return fail("equal_text operands must be strings or arrays of strings")
			}
		}
	case "cast":
		if !slices.Contains([]JSONType{StringType, NumberType, IntegerType, BooleanType}, expression.to) {
			return fail("cast supports scalar types only")
		}
		expression.result = expression.to
	case "merge_usage":
		if len(expression.items) < 2 {
			return fail("merge_usage requires at least two snapshots")
		}
		for _, item := range expression.items {
			if !isAssignable(item.result, ObjectType) && item.result != NullType {
				return fail("merge_usage snapshots must be core usage objects or null")
			}
		}
	case "merge", "merge_deep":
		if expression.op == "merge" && !slices.Contains([]string{"reject", "first", "last"}, expression.policy) {
			return fail("merge requires reject, first or last policy")
		}
		for _, item := range expression.items {
			if !isAssignable(item.result, ObjectType) {
				return fail(expression.op + " inputs must be objects")
			}
		}
	case "keys", "entries":
		if !isAssignable(expression.source.result, ObjectType) {
			return fail(expression.op + " source must be an object")
		}
		expression.schema = &ValueSchema{Type: ArrayType, Items: &ValueSchema{Type: StringType}}
		if expression.op == "entries" {
			if expression.policy != "" && expression.policy != "preserve" {
				return fail("entries policy must be preserve or omitted")
			}
			expression.schema.Items = &ValueSchema{Type: ObjectType, Required: []string{"key", "value"}, Properties: map[string]ValueSchema{"key": {Type: StringType}, "value": {Type: AnyType}}}
		}
	case "from_entries":
		if !isAssignable(expression.source.result, ArrayType) || !slices.Contains([]string{"reject", "identical", "first", "last"}, expression.policy) {
			return fail("from_entries requires an array and reject, identical, first or last duplicate policy")
		}
		if (expression.policy == "last" || expression.policy == "first") && expression.onConflict != nil {
			return fail(expression.policy + " duplicate policy cannot produce a conflict diagnostic")
		}
	case "length":
		if !isAssignable(expression.source.result, ArrayType) {
			return fail("length requires an array")
		}
	case "project":
		if !isAssignable(expression.source.result, ObjectType) {
			return fail("project source must be an object")
		}
		if !slices.Contains([]string{"include", "exclude"}, expression.policy) {
			return fail("project requires include or exclude policy")
		}
		expression.keys = slices.Clone(source.Keys)
		for index, key := range expression.keys {
			expression.keys[index] = coreJSONKey(key)
		}
		slices.Sort(expression.keys)
		for index := 1; index < len(expression.keys); index++ {
			if expression.keys[index] == expression.keys[index-1] {
				return fail("project keys must be unique")
			}
		}
	case "concat":
		for _, item := range expression.items {
			if !isAssignable(item.result, ArrayType) {
				return fail("concat inputs must be arrays")
			}
		}
	case "join":
		hasItems := source.present.has("items")
		hasItems = hasItems || source.Items != nil
		if hasItems == (expression.source != nil) {
			return fail("join requires exactly one of items or source")
		}
		if expression.source != nil && !isAssignable(expression.source.result, ArrayType) {
			return fail("join source must be an array of strings")
		}
		for _, item := range expression.items {
			if !isAssignable(item.result, StringType) {
				return fail("join inputs must be strings")
			}
		}
	case "sort", "associate":
		if !isAssignable(expression.source.result, ArrayType) {
			return fail("source must be an array")
		}
		pointer, err := parsePointer(source.Key)
		if err != nil {
			return fail("key must be a JSON pointer")
		}
		expression.pointer = pointer
	case "equal":
		if len(expression.items) != 2 {
			return fail("equal requires exactly two operands")
		}
	case "integer":
		switch expression.operation {
		case "add":
			if len(expression.items) < 2 {
				return fail("integer add requires at least two operands")
			}
			expression.result = IntegerType
		case "subtract", "multiply", "divide", "remainder", "lt", "lte", "gt", "gte":
			if len(expression.items) != 2 {
				return fail("integer " + expression.operation + " requires exactly two operands")
			}
			expression.result = BooleanType
			if slices.Contains([]string{"subtract", "multiply", "divide", "remainder"}, expression.operation) {
				expression.result = IntegerType
			}
		default:
			return fail("integer operation must be add, subtract, multiply, divide, remainder, lt, lte, gt or gte")
		}
		for _, item := range expression.items {
			if !isAssignable(item.result, NumberType) {
				return fail("integer operands must produce numbers")
			}
		}
	case "all", "any":
		for _, item := range expression.items {
			if !isAssignable(item.result, BooleanType) {
				return fail("boolean operands required")
			}
		}
	case "not":
		if !isAssignable(expression.source.result, BooleanType) {
			return fail("boolean operand required")
		}
	case "parse_json":
		if !isAssignable(expression.source.result, StringType) {
			return fail("parse_json requires a string")
		}
	}
	return nil
}

func schemaAtPointer(schema *ValueSchema, pointer []string) (*ValueSchema, error) {
	for _, key := range pointer {
		if schema == nil || schema.Type == AnyType {
			return nil, nil
		}
		if schema.Type == ArrayType {
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 || strconv.Itoa(index) != key {
				return nil, fmt.Errorf("array pointer index must be a nonnegative integer")
			}
			schema = schema.Items
			continue
		}
		if schema.Type != ObjectType {
			return nil, fmt.Errorf("cannot traverse scalar field")
		}
		child, exists := schema.Properties[key]
		if !exists {
			if schema.AllowUnknown {
				return nil, nil
			}
			return nil, fmt.Errorf("field %q is not declared by the input schema", key)
		}
		schema = &child
	}
	return schema, nil
}

func escapePointer(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

func checkExpressionOutput(expression *compiledExpression, schema *ValueSchema, limits Limits) error {
	if schema == nil {
		return nil
	}
	if !isAssignable(expression.result, schema.Type) {
		return fmt.Errorf("%s: result type does not match output schema", expression.path)
	}
	if expression.op == "literal" {
		return checkValueSchema(expression.value, schema, expression.path, 1, limits)
	}
	if expression.op == "if" {
		if err := checkExpressionOutput(expression.then, schema, limits); err != nil {
			return err
		}
		if expression.otherwise != nil {
			return checkExpressionOutput(expression.otherwise, schema, limits)
		}
	}
	if expression.op == "choose" {
		for _, key := range sortedKeys(expression.cases) {
			if err := checkExpressionOutput(expression.cases[key], schema, limits); err != nil {
				return err
			}
		}
		if expression.otherwise != nil {
			return checkExpressionOutput(expression.otherwise, schema, limits)
		}
	}
	if schema.Type == ObjectType && expression.op == "object" {
		for _, key := range schema.Required {
			child := expression.fields[key]
			if child == nil || child.op == "omit" {
				return fmt.Errorf("%s: required output field %q has no mapping", expression.path, key)
			}
		}
		for _, key := range expression.fieldKeys {
			property, exists := schema.Properties[key]
			if !exists {
				if !schema.AllowUnknown {
					return fmt.Errorf("%s: output field %q is not declared", expression.path, key)
				}
				continue
			}
			if err := checkExpressionOutput(expression.fields[key], &property, limits); err != nil {
				return err
			}
		}
	}
	if schema.Type == ArrayType && schema.Items != nil {
		if expression.op == "keys" && !isAssignable(StringType, schema.Items.Type) {
			return fmt.Errorf("%s: keys result items are strings", expression.path)
		}
		if expression.op == "map" {
			return checkExpressionOutput(expression.body, schema.Items, limits)
		}
		if expression.op == "array" {
			for _, item := range expression.items {
				if err := checkExpressionOutput(item, schema.Items, limits); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// --- expression_fields.go ---

type expressionFieldMask uint32

var expressionFieldNames = [...]string{
	"op", "operation", "name", "namespace", "keyMode", "from", "path", "value",
	"fields", "items", "source", "body", "when", "then", "otherwise", "cases",
	"values", "to", "key", "keys", "prefixes", "policy", "onConflict", "onUnknown",
	"diagnostic", "reason", "ref", "required", "region", "scope", "domain",
}

var expressionFieldBits = func() map[string]expressionFieldMask {
	fields := make(map[string]expressionFieldMask, len(expressionFieldNames))
	for index, name := range expressionFieldNames {
		fields[name] = 1 << index
	}
	return fields
}()

var expressionOperationInfo = func() map[string]*OperationInfo {
	info := make(map[string]*OperationInfo, len(expressionOperations))
	for index := range expressionOperations {
		if _, seen := info[expressionOperations[index].Name]; !seen {
			info[expressionOperations[index].Name] = &expressionOperations[index]
		}
	}
	return info
}()

type expressionFieldContract struct{ allowed, required expressionFieldMask }

var expressionFieldContracts = func() map[string]expressionFieldContract {
	contracts := make(map[string]expressionFieldContract, len(expressionOperations))
	for _, operation := range expressionOperations {
		contract := expressionFieldContract{allowed: expressionFieldBits["op"]}
		for _, name := range operation.Fields {
			contract.allowed |= expressionFieldBits[name]
		}
		for _, name := range operation.Required {
			contract.required |= expressionFieldBits[name]
		}
		contracts[operation.Name] = contract
	}
	return contracts
}()

func (fields expressionFieldMask) has(name string) bool { return fields&expressionFieldBits[name] != 0 }

// Presence in JSON cannot stand in for the current Go value: callers can build
// or edit expressions after decoding. Empty omitzero slices still count.
func (expression *Expression) valueFields() expressionFieldMask {
	values := [...]bool{
		true, expression.Operation != "", expression.Name != "", expression.Namespace != "",
		expression.KeyMode != "", expression.From != "", expression.Path != "", !expression.Value.IsZero(),
		len(expression.Fields) != 0, len(expression.Items) != 0, expression.Source != nil, expression.Body != nil,
		expression.When != nil, expression.Then != nil, expression.Otherwise != nil, len(expression.Cases) != 0,
		len(expression.Values) != 0, expression.To != "", expression.Key != "", expression.Keys != nil,
		expression.Prefixes != nil, expression.Policy != "", expression.OnConflict != nil, expression.OnUnknown != nil,
		expression.Diagnostic != nil, expression.Reason != "", expression.Ref != "", expression.Required, expression.Region != "",
		expression.Scope != "", expression.Domain != "",
	}
	var fields expressionFieldMask
	for index, hasValue := range values {
		if hasValue {
			fields |= 1 << index
		}
	}
	return fields
}

func checkExpressionFields(expression Expression, operation OperationInfo, path string) error {
	if len(expression.unknownKeys) != 0 {
		return fmt.Errorf("%s/%s: field is not allowed for %s", path, expression.unknownKeys[0], operation.Name)
	}
	contract := expressionFieldContracts[operation.Name]
	value := expression.valueFields()
	for _, fields := range [...]expressionFieldMask{expression.present, value} {
		if forbidden := fields &^ contract.allowed; forbidden != 0 {
			key := expressionFieldNames[bits.TrailingZeros32(uint32(forbidden))]
			return fmt.Errorf("%s/%s: field is not allowed for %s", path, key, operation.Name)
		}
	}
	if missing := contract.required &^ (value | expressionFieldBits["region"] | expressionFieldBits["domain"]); missing != 0 {
		for _, key := range operation.Required {
			if missing.has(key) {
				return fmt.Errorf("%s/%s is required for %s", path, key, operation.Name)
			}
		}
	}
	// A zero Value is Go-only absence, never a valid literal enum member.
	for key, member := range expression.Values {
		if member.IsZero() {
			return fmt.Errorf("%s/values/%s: absent JSON value requires omission", path, escapePointer(key))
		}
	}
	return nil
}

// --- expression_reference.go ---

type referenceContext struct {
	regions                                     regionScope
	name                                        string
	input, root, item                           *ValueSchema
	coreInput, coreRoot, coreItem, walkCoreItem reflect.Type
	permissions                                 uint32
	bindingDepth, indexDepth                    int
	streamPrimitiveUsed                         *bool
}

type compiledReference struct {
	isScopeIndependent bool
	expansionDepth     int
	expression         *compiledExpression
	dependencies       []string
	bindings           map[string]expressionBinding
	stateSlots         map[string]expressionBinding
	indexes            map[string]int
	streamIndexes      map[string]int
	trackers           map[string]bool
	namespaces         map[string]int
}

func referenceKey(name string, scope expressionScope) referenceContext {
	key := referenceContext{name: name, input: scope.input, root: scope.root, item: scope.item, regions: scope.regions,
		coreInput: scope.coreInput, coreRoot: scope.coreRoot, coreItem: scope.coreItem, walkCoreItem: scope.walkCoreItem,
		bindingDepth: scope.bindingDepth, indexDepth: scope.indexDepth, streamPrimitiveUsed: scope.streamPrimitiveUsed}
	for index, enabled := range [...]bool{scope.canReadNativeFrame, scope.canUseStreamPrimitives, scope.hasInputScope,
		scope.isIteration, scope.isSingleVisit, scope.isWalk, scope.wireCapture, scope.canReadRuntime,
		scope.canReadOutputStream, scope.canReadNative, scope.canWriteStreamIndexes, scope.isWireContract, scope.canReadFrameUsage, scope.canReadOperation, scope.canReadClientOutput, scope.canReadContinuation, scope.canSelectCarrier, scope.canRequireDisposition, scope.canReadEncodingState} {
		if enabled {
			key.permissions |= 1 << index
		}
	}
	return key
}

func (reference compiledReference) matches(scope expressionScope) bool {
	if reference.isScopeIndependent {
		return true
	}
	return maps.Equal(reference.bindings, scope.bindings) && maps.Equal(reference.stateSlots, scope.stateSlots) &&
		maps.Equal(reference.indexes, scope.indexes) && maps.Equal(reference.streamIndexes, scope.streamIndexes) &&
		maps.Equal(reference.trackers, scope.trackerChannels) && maps.Equal(reference.namespaces, scope.outputNamespaces)
}

func captureReferenceScope(scope expressionScope) compiledReference {
	return compiledReference{bindings: scope.bindings, stateSlots: scope.stateSlots, indexes: scope.indexes,
		streamIndexes: scope.streamIndexes, trackers: maps.Clone(scope.trackerChannels), namespaces: scope.outputNamespaces}
}

func (compiler *expressionCompiler) buildReferenceKey(name string, scope expressionScope) referenceContext {
	key := referenceKey(name, scope)
	if compiler.independentReferences[name] {
		key.bindingDepth, key.indexDepth = 0, 0
	}
	return key
}

// Eligibility follows the already validated graph. Unknown or stateful operations
// retain the complete lexical context; no new permission is granted by sharing.
func (compiler *expressionCompiler) isScopeIndependent(expression *compiledExpression) bool {
	if expression == nil {
		return true
	}
	if independent, exists := compiler.independentExpressions[expression]; exists {
		return independent
	}
	if compiler.independentExpressions == nil {
		compiler.independentExpressions = make(map[*compiledExpression]bool)
	}
	compiler.independentExpressions[expression] = false
	switch expression.op {
	case "read":
		if expression.from != "input" && expression.from != "root" && expression.from != "item" && expression.from != "context" {
			return false
		}
	case "omit", "literal", "object", "array", "if", "choose", "project", "keys", "length", "concat", "join", "sort",
		"parse_json", "stringify_json", "split_data_uri", "exists", "present", "type", "is_integer", "is_integral", "integer", "not",
		"enum", "cast", "strip_prefix", "trim_prefix", "lower", "quote_string", "has_prefix", "contains", "has_control", "matches_charset",
		"equal", "equal_text", "all", "any", "entries", "utf16_length":
	default:
		return false
	}
	for _, child := range []*compiledExpression{expression.source, expression.body, expression.when, expression.then, expression.otherwise} {
		if !compiler.isScopeIndependent(child) {
			return false
		}
	}
	for _, child := range expression.fields {
		if !compiler.isScopeIndependent(child) {
			return false
		}
	}
	for _, child := range expression.items {
		if !compiler.isScopeIndependent(child) {
			return false
		}
	}
	for _, child := range expression.cases {
		if !compiler.isScopeIndependent(child) {
			return false
		}
	}
	compiler.independentExpressions[expression] = true
	return true
}

func (compiler *expressionCompiler) compileReference(name, path string, scope expressionScope, depth int) (*compiledExpression, error) {
	definition, exists := compiler.references[name]
	if !exists || compiler.resolving[name] {
		return nil, fmt.Errorf("%s/ref: unknown or recursive expression %q", path, name)
	}
	compiler.used[name] = true
	key := compiler.buildReferenceKey(name, scope)
	for _, reference := range compiler.instances[key] {
		if !reference.matches(scope) {
			continue
		}
		maximumDepth := depth + reference.expansionDepth
		if maximumDepth > compiler.limits.Depth {
			return nil, fmt.Errorf("%s: referenced program exceeds expression depth limit (%d/%d)", path, maximumDepth, compiler.limits.Depth)
		}
		compiler.maximumDepth = max(compiler.maximumDepth, maximumDepth)
		compiler.includeReferences(reference.dependencies)
		return reference.expression, nil
	}
	parent := compiler.mappingReferences
	dependencies := map[string]Expression{name: definition}
	compiler.mappingReferences = dependencies
	compiler.resolving[name] = true
	parentDepth := compiler.maximumDepth
	compiler.maximumDepth = depth
	compiled, err := compiler.compile(definition, referencePath(path, name), scope, depth+1)
	expansionDepth := compiler.maximumDepth - depth
	compiler.maximumDepth = max(parentDepth, compiler.maximumDepth)
	delete(compiler.resolving, name)
	compiler.mappingReferences = parent
	if err != nil {
		return nil, err
	}
	reference := captureReferenceScope(scope)
	reference.expression, reference.expansionDepth, reference.dependencies = compiled, expansionDepth, sortedKeys(dependencies)
	reference.isScopeIndependent = compiler.isScopeIndependent(compiled)
	if compiler.independentReferences == nil {
		compiler.independentReferences = make(map[string]bool)
	}
	compiler.independentReferences[name] = reference.isScopeIndependent
	key = compiler.buildReferenceKey(name, scope)
	if compiler.instances == nil {
		compiler.instances = make(map[referenceContext][]compiledReference)
	}
	compiler.instances[key] = append(compiler.instances[key], reference)
	compiler.includeReferences(reference.dependencies)
	return compiled, nil
}

func (compiler *expressionCompiler) includeReferences(names []string) {
	if compiler.mappingReferences != nil {
		for _, name := range names {
			compiler.mappingReferences[name] = compiler.references[name]
		}
	}
}

func referencePath(callPath, name string) string {
	base := "/expressions/"
	for _, prefix := range []string{"/spec/", "/mapping/"} {
		if strings.HasPrefix(callPath, prefix) {
			base = prefix + "expressions/"
			break
		}
	}
	return base + escapePointer(name)
}

// --- expression_value.go ---

var comparisonTextDecoder = sonic.Config{ValidateString: true}.Froze()

func readArray(value Value) ([]Value, error) {
	if valueType(value) != ArrayType {
		return nil, fmt.Errorf("expected an array")
	}
	var items []Value
	err := value.Decode(&items)
	return items, err
}

func readBoolean(value Value) (bool, error) {
	// Conditions usually already contain a canonical boolean from the evaluator.
	switch value.raw {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	if valueType(value) != BooleanType {
		return false, fmt.Errorf("expected a boolean")
	}
	var result bool
	err := value.Decode(&result)
	return result, err
}

type jsonTextOwnership uint8

const (
	ownedJSONText jsonTextOwnership = iota
	borrowedJSONText
	borrowedNonObjectJSONText
)

func readString(value Value) (string, error) {
	text, _, err := readJSONText(value, ownedJSONText)
	return text, err
}

func readJSONText(value Value, ownership jsonTextOwnership) (string, bool, error) {
	raw := strings.TrimSpace(value.raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false, fmt.Errorf("expected a string")
	}
	if text, isPlain := plainJSONText(raw); isPlain {
		switch ownership {
		case borrowedJSONText:
			return text, true, nil
		case borrowedNonObjectJSONText:
			first := skipJSONSpace(text, 0)
			if first == len(text) || text[first] != '{' {
				return text, true, nil
			}
		}
		return strings.Clone(text), false, nil
	}
	var result string
	err := value.Decode(&result)
	return result, false, err
}

func readComparisonString(value Value) (string, error) {
	raw := strings.TrimSpace(value.raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", fmt.Errorf("expected a string")
	}
	if text, isPlain := plainJSONText(raw); isPlain {
		return text, nil
	}
	var text string
	err := comparisonTextDecoder.UnmarshalFromString(raw, &text)
	return text, err
}

// Callers have already selected a validated JSON string.
func plainJSONText(raw string) (string, bool) {
	text := raw[1 : len(raw)-1]
	return text, strings.IndexByte(text, '\\') < 0 && utf8.ValidString(text)
}

func castValue(value Value, target JSONType) (Value, error) {
	kind := valueType(value)
	if value.IsZero() || value.IsNull() {
		return Value{}, fmt.Errorf("cannot cast absent or null scalar")
	}
	if kind == target || (kind == IntegerType && target == NumberType) {
		return value, nil
	}
	if target == StringType && (kind == NumberType || kind == IntegerType || kind == BooleanType) {
		return StringValue(value.raw), nil
	}
	if kind == StringType {
		text, _ := readString(value)
		if target == BooleanType {
			if text == "true" {
				return EncodeValue(true)
			}
			if text == "false" {
				return EncodeValue(false)
			}
			return Value{}, fmt.Errorf("boolean strings must be true or false")
		}
		parsed, err := ParseValue([]byte(text))
		if err != nil {
			return Value{}, err
		}
		actual := valueType(parsed)
		if (target == IntegerType && actual == IntegerType) || (target == NumberType && (actual == IntegerType || actual == NumberType)) {
			return parsed, nil
		}
	}
	return Value{}, fmt.Errorf("unsupported or lossy scalar conversion to %s", target)
}
