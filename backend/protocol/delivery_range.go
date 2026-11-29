package protocol

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/elysia-api/backend/protocol/stream"
)

// --- delivery_range_compile.go ---

type deliveryTextFastKind uint8

const (
	rangeTextFastNone deliveryTextFastKind = iota
	rangeTextCoreDelta
	rangeTextWireChoices
)

type deliveryRangeFastKind uint8

const (
	rangeRefFastNone deliveryRangeFastKind = iota
	rangeRefCoreMetadataEmpty
	rangeRefWireChoicesAnnotationsEmpty
)

type compiledDeliveryRange struct {
	measure, texts, ranges runtimeExpression
	measuresUTF16          bool
	fastTexts              deliveryTextFastKind
	fastRanges             deliveryRangeFastKind
}

func isEmptyArrayPlan(plan *compiledOutputPlan) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	return (plan.expression.op == "literal" && plan.expression.value.raw == "[]") ||
		(plan.expression.op == "array" && len(plan.items) == 0)
}

func isItemReadPath(plan *compiledOutputPlan, path ...string) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	if expr.op != "read" || expr.from != "item" || len(expr.pointer) != len(path) {
		return false
	}
	for i := range path {
		if expr.pointer[i] != path[i] {
			return false
		}
	}
	return true
}

func isIfPresentReadElseEmpty(plan *compiledOutputPlan, fromItem bool, path ...string) bool {
	if plan == nil || plan.expression == nil || plan.expression.op != "if" || !isEmptyArrayPlan(plan.otherwise) {
		return false
	}
	if plan.when == nil || plan.when.expression == nil || (plan.when.expression.op != "present" && plan.when.expression.op != "exists") {
		return false
	}
	if fromItem {
		return isItemReadPath(plan.when.source, path...) && isItemReadPath(plan.then, path...)
	}
	return isRootOrInputReadPath(plan.when.source, path...) && isRootOrInputReadPath(plan.then, path...)
}

func detectFastDeliveryTexts(plan *compiledOutputPlan) deliveryTextFastKind {
	if plan == nil || plan.expression == nil {
		return rangeTextFastNone
	}
	expr := plan.expression
	// Case 1: core semantic-event-texts: if(present(/itemId), if(equal(type(/delta), "string"), [{key:/itemId, text:/delta, mode:"append", path:"/delta"}], ...))
	if expr.op == "if" && plan.when != nil && plan.when.expression != nil && plan.when.expression.op == "present" &&
		isRootOrInputReadPath(plan.when.source, "itemId") && plan.then != nil && plan.then.expression != nil && plan.then.expression.op == "if" {
		inner := plan.then
		if inner.when != nil && inner.when.expression != nil && inner.when.expression.op == "equal" && len(inner.when.items) == 2 &&
			inner.when.items[0].expression != nil && inner.when.items[0].expression.op == "type" && isRootOrInputReadPath(inner.when.items[0].source, "delta") &&
			inner.when.items[1].expression != nil && inner.when.items[1].expression.op == "literal" && inner.when.items[1].expression.value.raw == `"string"` &&
			inner.then != nil && inner.then.expression != nil && inner.then.expression.op == "array" && len(inner.then.items) == 1 {
			obj := inner.then.items[0]
			if obj.expression != nil && obj.expression.op == "object" {
				fields, _ := obj.readCollections()
				if len(fields) == 4 {
					matched := 0
					for _, f := range fields {
						switch f.key {
						case "key":
							if isRootOrInputReadPath(f.expression, "itemId") {
								matched++
							}
						case "text":
							if isRootOrInputReadPath(f.expression, "delta") {
								matched++
							}
						case "mode":
							if f.expression.expression != nil && f.expression.expression.op == "literal" && f.expression.expression.value.raw == `"append"` {
								matched++
							}
						case "path":
							if f.expression.expression != nil && f.expression.expression.op == "literal" && f.expression.expression.value.raw == `"/delta"` {
								matched++
							}
						}
					}
					if matched == 4 {
						return rangeTextCoreDelta
					}
				}
			}
		}
	}
	// Case 2: wire delivery-event-texts: map(if(present(/choices), /choices, []), if(equal(type(item/delta/content), "string"), {key: cast(string, item/index), text: item/delta/content, mode: "append", path: "/delta/content"}, omit))
	if expr.op == "map" && isIfPresentReadElseEmpty(plan.source, false, "choices") &&
		plan.body != nil && plan.body.expression != nil && plan.body.expression.op == "if" &&
		(plan.body.otherwise == nil || (plan.body.otherwise.expression != nil && plan.body.otherwise.expression.op == "omit")) {
		b := plan.body
		if b.when != nil && b.when.expression != nil && b.when.expression.op == "equal" && len(b.when.items) == 2 &&
			b.when.items[0].expression != nil && b.when.items[0].expression.op == "type" && isItemReadPath(b.when.items[0].source, "delta", "content") &&
			b.when.items[1].expression != nil && b.when.items[1].expression.op == "literal" && b.when.items[1].expression.value.raw == `"string"` &&
			b.then != nil && b.then.expression != nil && b.then.expression.op == "object" {
			fields, _ := b.then.readCollections()
			if len(fields) == 4 {
				matched := 0
				for _, f := range fields {
					switch f.key {
					case "key":
						if f.expression.expression != nil && f.expression.expression.op == "cast" && f.expression.expression.to == StringType && isItemReadPath(f.expression.source, "index") {
							matched++
						}
					case "text":
						if isItemReadPath(f.expression, "delta", "content") {
							matched++
						}
					case "mode":
						if f.expression.expression != nil && f.expression.expression.op == "literal" && f.expression.expression.value.raw == `"append"` {
							matched++
						}
					case "path":
						if f.expression.expression != nil && f.expression.expression.op == "literal" && f.expression.expression.value.raw == `"/delta/content"` {
							matched++
						}
					}
				}
				if matched == 4 {
					return rangeTextWireChoices
				}
			}
		}
	}
	return rangeTextFastNone
}

func detectFastDeliveryRanges(plan *compiledOutputPlan) deliveryRangeFastKind {
	if plan == nil || plan.expression == nil {
		return rangeRefFastNone
	}
	// Case 1: core semantic-event-ranges: let(..., flatmap(concat(if(present(/metadata)...), if(present(/item/metadata)...)), ...))
	if plan.expression.op == "let" && plan.body != nil && plan.body.expression != nil && plan.body.expression.op == "flatmap" &&
		plan.body.source != nil && plan.body.source.expression != nil && plan.body.source.expression.op == "concat" && len(plan.body.source.items) == 2 &&
		isIfPresentReadElseEmpty(plan.body.source.items[0], false, "metadata") &&
		isIfPresentReadElseEmpty(plan.body.source.items[1], false, "item", "metadata") {
		return rangeRefCoreMetadataEmpty
	}
	// Case 2: wire delivery-event-ranges: flatmap(if(present(/choices), /choices, []), let(..., map(if(present(item/delta/annotations), ...), ...)))
	if plan.expression.op == "flatmap" && isIfPresentReadElseEmpty(plan.source, false, "choices") &&
		plan.body != nil && plan.body.expression != nil && plan.body.expression.op == "let" &&
		plan.body.body != nil && plan.body.body.expression != nil && plan.body.body.expression.op == "map" &&
		isIfPresentReadElseEmpty(plan.body.body.source, true, "delta", "annotations") {
		return rangeRefWireChoicesAnnotationsEmpty
	}
	return rangeRefFastNone
}

func compileDeliveryRanges(declarations []ProtocolDeliveryRange, direction Direction, wire *ValueSchema, path string, compiler *expressionCompiler) ([]compiledDeliveryRange, error) {
	if len(declarations) == 0 {
		return nil, nil
	}
	if direction != EncodeResponse && direction != EncodeEvent {
		return nil, fmt.Errorf("%s: requires response or event encoding", path)
	}
	seen := make(map[string]bool, len(declarations))
	compiled := make([]compiledDeliveryRange, 0, len(declarations))
	textSchema := deliveryRecordSchema(map[string]JSONType{"key": StringType, "text": StringType, "mode": StringType, "path": StringType})
	rangeSchema := deliveryRecordSchema(map[string]JSONType{"key": StringType, "id": StringType, "start": NumberType, "end": NumberType, "path": StringType})
	for index, declaration := range declarations {
		at := fmt.Sprintf("%s/%d", path, index)
		if declaration.Name == "" || seen[declaration.Name] {
			return nil, fmt.Errorf("%s/name: requires a unique nonempty channel", at)
		}
		seen[declaration.Name] = true
		entry := compiledDeliveryRange{}
		stringSchema := &ValueSchema{Type: StringType}
		measure, err := compiler.compilePlan(declaration.Measure, at+"/measure", expressionScope{input: stringSchema, root: stringSchema, isWireContract: true}, 1)
		if err != nil {
			return nil, err
		}
		if !isAssignable(measure.expression.result, NumberType) {
			return nil, fmt.Errorf("%s/measure: requires an integer length", at)
		}
		entry.measuresUTF16 = measure.expression.op == "utf16_length" && measure.source.isInputIdentity()
		entry.measure, err = compiler.compileRuntimeExpression(measure)
		if err != nil {
			return nil, err
		}
		for _, selector := range []struct {
			name   string
			value  Expression
			schema *ValueSchema
			output *runtimeExpression
		}{{"texts", declaration.Texts, textSchema, &entry.texts}, {"ranges", declaration.Ranges, rangeSchema, &entry.ranges}} {
			plan, err := compiler.compilePlan(selector.value, at+"/"+selector.name, expressionScope{input: wire, root: wire, isWireContract: true}, 1)
			if err != nil {
				return nil, err
			}
			if err := checkExpressionOutput(plan.expression, selector.schema, compiler.limits); err != nil {
				return nil, fmt.Errorf("%s/%s: %w", at, selector.name, err)
			}
			if selector.name == "texts" {
				entry.fastTexts = detectFastDeliveryTexts(plan)
			} else {
				entry.fastRanges = detectFastDeliveryRanges(plan)
			}
			*selector.output, err = compiler.compileRuntimeExpression(plan)
			if err != nil {
				return nil, err
			}
		}
		compiled = append(compiled, entry)
	}
	return compiled, nil
}

func deliveryRecordSchema(fields map[string]JSONType) *ValueSchema {
	record := &ValueSchema{Type: ObjectType, Properties: make(map[string]ValueSchema, len(fields)), Required: sortedKeys(fields)}
	for name, kind := range fields {
		record.Properties[name] = ValueSchema{Type: kind}
	}
	return &ValueSchema{Type: ArrayType, Items: record}
}

// --- delivery_range_positions.go ---

type deliveryTextPositions struct {
	source, output int64
	diverged       bool
	spans          []streamPositionSpan
}

func (positions *deliveryTextPositions) append(before, after string, measure func(string) (int64, error)) error {
	sourceLength, err := measure(before)
	if err != nil {
		return err
	}
	outputLength := sourceLength
	if before != after {
		outputLength, err = measure(after)
		if err != nil {
			return err
		}
	}
	if sourceLength > math.MaxInt64-positions.source || outputLength > math.MaxInt64-positions.output {
		return deliveryRangeIssue(LimitExceeded, "/range", "delivery position exceeds integer range")
	}
	if before == after {
		if positions.diverged {
			positions.addSpan(positions.source, positions.output, sourceLength)
		}
	} else {
		if !positions.diverged {
			positions.addSpan(0, 0, positions.source)
			positions.diverged = true
		}
		prefix, suffix := unchangedTextEdges(before, after)
		prefixLength, err := measure(before[:prefix])
		if err != nil {
			return err
		}
		suffixLength, err := measure(before[len(before)-suffix:])
		if err != nil {
			return err
		}
		// Coordinates must compose across substring boundaries. A custom
		// measure that cannot establish this fact cannot establish this proof.
		if prefixLength > sourceLength-suffixLength || prefixLength > outputLength-suffixLength {
			return deliveryRangeIssue(InvalidInput, "/measure", "text measure is inconsistent across unchanged regions")
		}
		positions.addSpan(positions.source, positions.output, prefixLength)
		positions.addSpan(positions.source+sourceLength-suffixLength, positions.output+outputLength-suffixLength, suffixLength)
	}
	positions.source += sourceLength
	positions.output += outputLength
	return nil
}

func (positions *deliveryTextPositions) addSpan(source, output, length int64) {
	if length == 0 {
		return
	}
	if count := len(positions.spans); count != 0 {
		last := &positions.spans[count-1]
		if last.local+last.length == source && last.output+last.length == output {
			last.length += length
			return
		}
	}
	positions.spans = append(positions.spans, streamPositionSpan{local: source, output: output, length: length})
}

func (positions *deliveryTextPositions) project(start, end int64) (int64, int64, error) {
	if start < 0 || end < start || end > positions.source {
		return 0, 0, deliveryRangeIssue(InvalidAssociation, "/range", "reference exceeds observed source text")
	}
	if !positions.diverged {
		return start, end, nil
	}
	index := sort.Search(len(positions.spans), func(index int) bool {
		span := positions.spans[index]
		return span.local+span.length >= end
	})
	if index == len(positions.spans) || positions.spans[index].local > start {
		return 0, 0, deliveryRangeIssue(ConversionRejected, "/range", "reference intersects rewritten or unproven text")
	}
	span := positions.spans[index]
	offset := span.output - span.local
	return start + offset, end + offset, nil
}

func unchangedTextEdges(before, after string) (prefix, suffix int) {
	return stream.UnchangedTextEdges(before, after)
}

func deliveryRangeIssue(code IssueCode, path, reason string) error {
	return &declaredRejectionError{diagnostic: RejectDiagnostic{Code: code, Stage: "wire", Path: path}, reason: reason}
}

// --- delivery_range_read.go ---

type deliveryTextObservation struct{ key, text, mode, path string }
type deliveryRangeObservation struct {
	key, id, path string
	start, end    int64
}

func deliveryEvaluation(ctx context.Context, view *inputView, limits Limits) evaluation {
	return evaluation{ctx: ctx, input: view.value, root: view.value, inputView: view,
		valueReader: &view.borrowed, objectReader: view.objectReader(), budget: &evaluationBudget{limits: limits, stepLimit: limits.Nodes}}
}

func readDeliveryRecords(plan runtimeExpression, state evaluation) ([]JSONOutput, error) {
	value, err := plan.build(state)
	if err != nil {
		return nil, err
	}
	return plannedArrayItems(value.output)
}

var (
	deliveryKeyPtr   = []string{"key"}
	deliveryTextPtr  = []string{"text"}
	deliveryModePtr  = []string{"mode"}
	deliveryPathPtr  = []string{"path"}
	deliveryIDPtr    = []string{"id"}
	deliveryStartPtr = []string{"start"}
	deliveryEndPtr   = []string{"end"}
)

func deliveryStringPtr(record JSONOutput, pointer []string, state evaluation) (string, error) {
	value, err := readOutputPointer(record, pointer, state.valueReader)
	if err != nil {
		return "", err
	}
	return readComparisonText(value)
}

func (declaration compiledDeliveryRange) readTexts(state evaluation) ([]deliveryTextObservation, error) {
	if state.documentTrace == nil {
		switch declaration.fastTexts {
		case rangeTextCoreDelta:
			if event, ok := state.coreDocument.(*Event); ok {
				if event.ItemID.IsZero() || event.ItemID.IsNull() {
					return nil, nil
				}
				if event.Delta.IsStringValue() {
					key, err := readString(event.ItemID)
					if err == nil && key != "" {
						text, err := readString(event.Delta)
						if err == nil {
							return []deliveryTextObservation{{key: key, text: text, mode: "append", path: "/delta"}}, nil
						}
					}
				}
			}
		case rangeTextWireChoices:
			if state.objectReader != nil && state.input.IsObject() {
				if obs, handled, err := readFastWireChoicesTexts(state); handled || err != nil {
					return obs, err
				}
			}
		}
	}
	records, err := readDeliveryRecords(declaration.texts, state)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	observations := make([]deliveryTextObservation, len(records))
	var seen map[string]bool
	if len(records) > 1 {
		seen = make(map[string]bool, len(records))
	}
	for index, record := range records {
		observation := &observations[index]
		if observation.key, err = deliveryStringPtr(record, deliveryKeyPtr, state); err != nil {
			return nil, err
		}
		if observation.text, err = deliveryStringPtr(record, deliveryTextPtr, state); err != nil {
			return nil, err
		}
		if observation.mode, err = deliveryStringPtr(record, deliveryModePtr, state); err != nil {
			return nil, err
		}
		if observation.path, err = deliveryStringPtr(record, deliveryPathPtr, state); err != nil {
			return nil, err
		}
		if observation.key == "" || (seen != nil && seen[observation.key]) {
			return nil, deliveryRangeIssue(InvalidAssociation, observation.path, "delivery texts require unique nonempty keys within a frame")
		}
		if seen != nil {
			seen[observation.key] = true
		}
		if observation.mode != "append" && observation.mode != "snapshot" {
			return nil, deliveryRangeIssue(InvalidInput, observation.path, "delivery text mode must be append or snapshot")
		}
	}
	return observations, nil
}

func (declaration compiledDeliveryRange) readRanges(state evaluation) ([]deliveryRangeObservation, error) {
	if state.documentTrace == nil {
		switch declaration.fastRanges {
		case rangeRefCoreMetadataEmpty:
			if event, ok := state.coreDocument.(*Event); ok {
				if len(event.Metadata) == 0 && (event.Item == nil || len(event.Item.Metadata) == 0) {
					return nil, nil
				}
			}
		case rangeRefWireChoicesAnnotationsEmpty:
			if state.objectReader != nil && state.input.IsObject() {
				if empty, ok := checkFastWireChoicesNoAnnotations(state); ok && empty {
					return nil, nil
				}
			}
		}
	}
	records, err := readDeliveryRecords(declaration.ranges, state)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	observations := make([]deliveryRangeObservation, len(records))
	var seen map[[2]string]bool
	if len(records) > 1 {
		seen = make(map[[2]string]bool, len(records))
	}
	for index, record := range records {
		observation := &observations[index]
		if observation.key, err = deliveryStringPtr(record, deliveryKeyPtr, state); err != nil {
			return nil, err
		}
		if observation.id, err = deliveryStringPtr(record, deliveryIDPtr, state); err != nil {
			return nil, err
		}
		if observation.path, err = deliveryStringPtr(record, deliveryPathPtr, state); err != nil {
			return nil, err
		}
		value, err := readOutputPointer(record, deliveryStartPtr, state.valueReader)
		if err != nil {
			return nil, err
		}
		if observation.start, err = readPlannedInteger(value); err != nil || observation.start < 0 {
			return nil, deliveryRangeIssue(InvalidInput, observation.path, "reference coordinates must be nonnegative integers")
		}
		value, err = readOutputPointer(record, deliveryEndPtr, state.valueReader)
		if err != nil {
			return nil, err
		}
		if observation.end, err = readPlannedInteger(value); err != nil || observation.end < 0 {
			return nil, deliveryRangeIssue(InvalidInput, observation.path, "reference coordinates must be nonnegative integers")
		}
		key := [2]string{observation.key, observation.id}
		if observation.key == "" || observation.id == "" || (seen != nil && seen[key]) || observation.start > observation.end {
			return nil, deliveryRangeIssue(InvalidAssociation, observation.path, "delivery references require unique identities and ordered coordinates")
		}
		if seen != nil {
			seen[key] = true
		}
	}
	return observations, nil
}

func (declaration compiledDeliveryRange) measureText(state evaluation, text string) (int64, error) {
	// The compiled primitive binds the common measure directly. Borrowing an
	// unescaped string never needs to re-encode a body solely to count its units.
	if declaration.measuresUTF16 {
		return int64(utf16TextLength(text)), state.ctx.Err()
	}
	state.input = StringValue(text)
	state.root = state.input
	state.inputView, state.objectReader = nil, nil
	state.inputReader, state.rootReader = nil, nil
	value, err := declaration.measure.build(state)
	if err != nil {
		return 0, err
	}
	length, err := readPlannedInteger(value.output)
	if err != nil || length < 0 {
		return 0, fmt.Errorf("%s: text measure must produce a nonnegative integer", declaration.measure.path())
	}
	return length, nil
}

var (
	deliveryChoicesDeltaPtr       = []string{"delta"}
	deliveryChoicesContentPtr     = []string{"delta", "content"}
	deliveryChoicesIndexPtr       = []string{"index"}
	deliveryChoicesAnnotationsPtr = []string{"delta", "annotations"}
)

func readFastWireChoicesTexts(state evaluation) ([]deliveryTextObservation, bool, error) {
	fields := state.objectReader.fieldsFor(state.input)
	if fields == nil {
		var err error
		fields, err = state.objectReader.readFields(state.input, state.valueReader)
		if err != nil {
			return nil, false, nil
		}
	}
	choices, exists := fields.readMember("choices")
	if !exists || choices.IsNull() {
		return nil, true, nil
	}
	if !choices.IsArray() {
		return nil, false, nil
	}
	items, err := choices.readArrayWithin(state.valueReader)
	if err != nil {
		return nil, false, nil
	}
	if len(items) == 0 {
		return nil, true, nil
	}
	var obs []deliveryTextObservation
	var seen map[string]bool
	for _, item := range items {
		content, err := readValuePointerWithin(item, deliveryChoicesContentPtr, state.valueReader)
		if err != nil {
			return nil, false, nil
		}
		if !content.IsStringValue() {
			continue
		}
		idxVal, err := readValuePointerWithin(item, deliveryChoicesIndexPtr, state.valueReader)
		if err != nil || idxVal.IsZero() {
			return nil, false, nil
		}
		key := idxVal.raw
		if len(key) == 0 || (key[0] < '0' || key[0] > '9') {
			return nil, false, nil
		}
		for i := 1; i < len(key); i++ {
			if key[i] < '0' || key[i] > '9' {
				return nil, false, nil
			}
		}
		text, err := readString(content)
		if err != nil {
			return nil, false, nil
		}
		if len(obs) == 1 && seen == nil {
			seen = map[string]bool{obs[0].key: true}
		}
		if seen != nil {
			if seen[key] {
				return nil, true, deliveryRangeIssue(InvalidAssociation, "/delta/content", "delivery texts require unique nonempty keys within a frame")
			}
			seen[key] = true
		}
		obs = append(obs, deliveryTextObservation{key: key, text: text, mode: "append", path: "/delta/content"})
	}
	return obs, true, nil
}

func checkFastWireChoicesNoAnnotations(state evaluation) (bool, bool) {
	fields := state.objectReader.fieldsFor(state.input)
	if fields == nil {
		var err error
		fields, err = state.objectReader.readFields(state.input, state.valueReader)
		if err != nil {
			return false, false
		}
	}
	choices, exists := fields.readMember("choices")
	if !exists || choices.IsNull() {
		return true, true
	}
	if !choices.IsArray() {
		return false, false
	}
	items, err := choices.readArrayWithin(state.valueReader)
	if err != nil {
		return false, false
	}
	for _, item := range items {
		ann, err := readValuePointerWithin(item, deliveryChoicesAnnotationsPtr, state.valueReader)
		if err != nil {
			return false, false
		}
		if !ann.IsZero() && !ann.IsNull() {
			return false, true
		}
	}
	return true, true
}

// --- delivery_range_stream.go ---

func (validation *WireStreamValidation) ConsumeTransformed(ctx context.Context, before, after Value, options EvaluationContext) error {
	return validation.consumeTransformed(options.withWireValidationContext(ctx), before, after, options, nil)
}

func (validation *WireStreamValidation) consumeTransformed(ctx context.Context, before, after Value, options EvaluationContext, view *inputView) error {
	if validation.direction != EncodeEvent {
		return operationMetadataError("/delivery", "transformed output requires an event output validator")
	}
	if options.Scope != validation.options.Scope {
		return operationMetadataError("/delivery", "transformed output scope does not match its validator")
	}
	if validation.packageStream == nil {
		return validation.consume(ctx, after, nil)
	}
	if before.raw == after.raw &&
		(options.continuation == nil || (!options.continuation.HasPending() && options.continuation.check(validation.compiled, EncodeEvent, options.Scope) == nil)) &&
		validation.compiled.nativeCodec != nil && validation.compiled.nativeCodec.ConsumeStreamReceipt != nil {
		scope := options.wireValidation
		if scope == nil {
			scope = scopedWireValidation(ctx)
		}
		if scope != nil {
			scope.mu.Lock()
			receipt := scope.receipt
			scope.mu.Unlock()
			if receipt.Kind != NativeReceiptNone && receipt.ProtocolHash == validation.compiled.hash && receipt.Span == spanIdentity(after.raw) {
				if handled, err := validation.compiled.nativeCodec.ConsumeStreamReceipt(validation, &receipt); handled {
					if err != nil {
						validation.AbortDelivery()
						return validation.compiled.mappingError(EncodeEvent, err)
					}
					return nil
				}
			}
		}
	}
	if !view.owns(after) {
		validation.view.bind(after)
		view = &validation.view
	}
	if err := validation.consume(ctx, after, view); err != nil {
		validation.AbortDelivery()
		return err
	}
	if err := validation.consumeDeliveryRanges(ctx, before, view); err != nil {
		validation.AbortDelivery()
		return validation.compiled.mappingError(EncodeEvent, err)
	}
	if binding := options.continuation; binding != nil {
		if err := binding.check(validation.compiled, EncodeEvent, options.Scope); err != nil {
			validation.AbortDelivery()
			return err
		}
		if err := binding.observe(ctx, view); err != nil {
			validation.AbortDelivery()
			return err
		}
	}
	return nil
}

func (validation *WireStreamValidation) consumeDeliveryRanges(ctx context.Context, before Value, after *inputView) error {
	declarations := validation.compiled.mappings[EncodeEvent].deliveryRanges
	if len(declarations) == 0 {
		return nil
	}
	prior := after
	if before.raw != after.value.raw {
		prior = newInputView(before)
	}
	limits := validation.compiled.limits
	beforeState, afterState := deliveryEvaluation(ctx, prior, limits), deliveryEvaluation(ctx, after, limits)
	if err := consumeRangeDeclarations(&validation.deliveryRanges, declarations, beforeState, afterState, prior == after); err != nil {
		return err
	}
	if ranges := validation.deliveryRanges; ranges != nil {
		state := validation.packageStream
		state.rangeItems, state.rangeBytes = ranges.items, ranges.bytes+ranges.stagedBytes
		if err := state.checkRetainedItems(0, "/delivery"); err != nil {
			return err
		}
		if err := state.checkRetainedBytes(state.identityBytes, "/delivery"); err != nil {
			return err
		}
		return state.commitRetention()
	}
	return nil
}

func consumeRangeDeclarations(owner **deliveryRangeStream, declarations []compiledDeliveryRange, beforeState, afterState evaluation, unchanged bool) error {
	for channel, declaration := range declarations {
		beforeTexts, err := declaration.readTexts(beforeState)
		if err != nil {
			return err
		}
		beforeRanges, err := declaration.readRanges(beforeState)
		if err != nil {
			return err
		}
		afterTexts, afterRanges := beforeTexts, beforeRanges
		if !unchanged {
			afterTexts, err = declaration.readTexts(afterState)
			if err != nil {
				return err
			}
			afterRanges, err = declaration.readRanges(afterState)
			if err != nil {
				return err
			}
		}
		if len(beforeTexts)+len(afterTexts)+len(afterRanges) == 0 {
			continue
		}
		if *owner == nil {
			*owner = &deliveryRangeStream{}
		}
		stream := *owner
		measure := func(text string) (int64, error) { return declaration.measureText(afterState, text) }
		if unchanged {
			for index := range beforeTexts {
				original := beforeTexts[index]
				pending := stream.edit(deliveryRangeKey{channel, original.key})
				count := len(pending.positions.next.spans)
				bytes, err := pending.observe(original, original, measure)
				if err != nil {
					return err
				}
				stream.items += len(pending.positions.next.spans) - count
				stream.stagedBytes += bytes
			}
		} else {
			afterByKey := make(map[string]deliveryTextObservation, len(afterTexts))
			for _, text := range afterTexts {
				afterByKey[text.key] = text
			}
			for _, original := range beforeTexts {
				text, exists := afterByKey[original.key]
				if !exists {
					// Removing an append still advances the source position. A later
					// reference cannot accidentally attach to the next delivered text.
					text = original
					text.text = ""
				}
				delete(afterByKey, original.key)
				pending := stream.edit(deliveryRangeKey{channel, original.key})
				count := len(pending.positions.next.spans)
				bytes, err := pending.observe(original, text, measure)
				if err != nil {
					return err
				}
				stream.items += len(pending.positions.next.spans) - count
				stream.stagedBytes += bytes
			}
			for _, text := range afterByKey {
				original := text
				original.text = ""
				pending := stream.edit(deliveryRangeKey{channel, text.key})
				count := len(pending.positions.next.spans)
				bytes, err := pending.observe(original, text, measure)
				if err != nil {
					return err
				}
				stream.items += len(pending.positions.next.spans) - count
				stream.stagedBytes += bytes
			}
		}
		if len(afterRanges) == 0 {
			continue
		}
		references := make(map[[2]string]deliveryRangeObservation, len(beforeRanges))
		for _, reference := range beforeRanges {
			references[[2]string{reference.key, reference.id}] = reference
		}
		for _, reference := range afterRanges {
			original, exists := references[[2]string{reference.key, reference.id}]
			key := deliveryRangeKey{channel, reference.key}
			pending, previous := stream.pending[key], stream.texts[key]
			if !exists || pending == nil && previous == nil {
				return deliveryRangeIssue(InvalidAssociation, reference.path, "reference has no proven original text association")
			}
			var start, end int64
			if pending != nil {
				start, end, err = pending.positions.project(original.start, original.end)
			} else {
				start, end, err = previous.positions.project(original.start, original.end)
			}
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

// --- delivery_range_stream_state.go ---

type deliveryRangeKey struct {
	channel int
	text    string
}

// Text observations retain digests, positions and an independently owned key.
// Source and delivered text share their digest until the first actual rewrite.
type deliveryStreamText struct {
	key       string
	source    *TextTracker
	output    *TextTracker
	positions deliveryTextPositions
}

type deliveryRangeStream struct {
	texts                     map[deliveryRangeKey]*deliveryStreamText
	pending                   map[deliveryRangeKey]*pendingDeliveryText
	items, bytes, stagedBytes int
}

// A transaction copies only the mutable tail span. Earlier intervals remain
// immutable and are searched in place, including after arbitrarily many edits.
type pendingDeliveryPositions struct {
	previous *deliveryTextPositions
	next     deliveryTextPositions
	base     int
	tail     [3]streamPositionSpan
}

func (pending *pendingDeliveryPositions) begin(previous *deliveryTextPositions) {
	pending.previous = previous
	pending.next = *previous
	pending.base = len(previous.spans)
	pending.next.spans = pending.tail[:0]
	if pending.base > 0 {
		pending.base--
		pending.next.spans = append(pending.next.spans, previous.spans[pending.base])
	}
}

func (pending *pendingDeliveryPositions) span(index int) streamPositionSpan {
	if index < pending.base {
		return pending.previous.spans[index]
	}
	return pending.next.spans[index-pending.base]
}

func (pending *pendingDeliveryPositions) project(start, end int64) (int64, int64, error) {
	if start < 0 || end < start || end > pending.next.source {
		return 0, 0, deliveryRangeIssue(InvalidAssociation, "/range", "reference exceeds observed source text")
	}
	if !pending.next.diverged {
		return start, end, nil
	}
	count := pending.base + len(pending.next.spans)
	index := sort.Search(count, func(index int) bool {
		span := pending.span(index)
		return span.local+span.length >= end
	})
	if index == count || pending.span(index).local > start {
		return 0, 0, deliveryRangeIssue(ConversionRejected, "/range", "reference intersects rewritten or unproven text")
	}
	span := pending.span(index)
	offset := span.output - span.local
	return start + offset, end + offset, nil
}

func (pending *pendingDeliveryPositions) commit() {
	previous := pending.previous
	if pending.base < len(previous.spans) {
		previous.spans[pending.base] = pending.next.spans[0]
		previous.spans = append(previous.spans, pending.next.spans[1:]...)
	} else {
		previous.spans = append(previous.spans, pending.next.spans...)
	}
	previous.source, previous.output, previous.diverged = pending.next.source, pending.next.output, pending.next.diverged
}

type pendingDeliveryText struct {
	previous  *deliveryStreamText
	positions pendingDeliveryPositions
	source    pendingStreamText
	output    pendingStreamText
}

func (stream *deliveryRangeStream) edit(key deliveryRangeKey) *pendingDeliveryText {
	if pending := stream.pending[key]; pending != nil {
		return pending
	}
	previous := stream.texts[key]
	isNew := previous == nil
	if isNew {
		previous = &deliveryStreamText{key: strings.Clone(key.text), source: &TextTracker{}}
		previous.output = previous.source
	}
	key.text = previous.key
	pending := &pendingDeliveryText{previous: previous,
		source: pendingStreamText{tracker: previous.source}, output: pendingStreamText{tracker: previous.output}}
	pending.positions.begin(&previous.positions)
	if stream.pending == nil {
		stream.pending = make(map[deliveryRangeKey]*pendingDeliveryText)
	}
	stream.pending[key] = pending
	if isNew {
		stream.items++
		stream.bytes += len(previous.key)
	}
	return pending
}

func (pending *pendingDeliveryText) observe(before, after deliveryTextObservation, measure func(string) (int64, error)) (int, error) {
	if before.mode != after.mode {
		return 0, deliveryRangeIssue(InvalidAssociation, after.path, "wire edit changed the text observation mode")
	}
	source, output := before.text, after.text
	if before.mode == "snapshot" {
		var err error
		source, err = pending.source.snapshotSuffix(source)
		if err != nil {
			return 0, deliveryRangeIssue(ConversionRejected, before.path, "source snapshot rewrote an already observed prefix")
		}
		output, err = pending.output.snapshotSuffix(output)
		if err != nil {
			return 0, deliveryRangeIssue(ConversionRejected, after.path, "output snapshot rewrote an already delivered prefix")
		}
	}
	if err := pending.positions.next.append(source, output, measure); err != nil {
		return 0, err
	}
	if source == output {
		output = source
	}
	if source != "" {
		pending.source.deltas = append(pending.source.deltas, source)
	}
	if output != "" {
		pending.output.deltas = append(pending.output.deltas, output)
	}
	if source == output {
		return len(source), nil
	}
	return len(source) + len(output), nil
}

func (stream *deliveryRangeStream) commit() error {
	if len(stream.pending) == 0 {
		return nil
	}
	if stream.texts == nil {
		stream.texts = make(map[deliveryRangeKey]*deliveryStreamText, len(stream.pending))
	}
	for key, pending := range stream.pending {
		previous := pending.previous
		if previous.output == previous.source && pending.positions.next.diverged {
			copy, err := cloneTextTracker(previous.source)
			if err != nil {
				return err
			}
			previous.output = copy
		}
		for _, delta := range pending.source.deltas {
			previous.source.Append(delta)
		}
		if previous.output != previous.source {
			for _, delta := range pending.output.deltas {
				previous.output.Append(delta)
			}
		}
		pending.positions.commit()
		stream.texts[key] = previous
	}
	clear(stream.pending)
	stream.stagedBytes = 0
	return nil
}
