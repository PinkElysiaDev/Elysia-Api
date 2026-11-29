package protocol

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic/ast"
	"github.com/elysia-api/backend/internal/jsonutil"
)

// --- plan_container.go ---

const operandWorkspaceCapacity = 4

func selectOperandStorage[T any](storage []T, count int) []T {
	if count > cap(storage) {
		return make([]T, count)
	}
	return storage[:count]
}

func (expression *expressionOperands) mergeObjects(operands []plannedOutput) (plannedOutput, error) {
	fields, err := expression.selectMergedFields(operands)
	if err != nil {
		return plannedOutput{}, err
	}
	output := JSONObject(fields)
	return plannedOutput{output, normalizedOutputBytes(output)}, nil
}

func (expression *expressionOperands) selectMergedFields(operands []plannedOutput) (map[string]JSONOutput, error) {
	fields := make(map[string]JSONOutput)
	for _, operand := range operands {
		selected, err := plannedObjectFields(operand.output)
		if err != nil {
			return nil, err
		}
		for _, field := range selected {
			if _, exists := fields[field.key]; exists {
				switch expression.policy {
				case "reject":
					return nil, fmt.Errorf("%s: conflicting merge field %q", expression.diagnosticPath(), field.key)
				case "first":
					continue
				}
			}
			fields[field.key] = field.value
		}
	}
	return fields, nil
}

func plannedObjectFields(output JSONOutput) ([]jsonOutputField, error) {
	return plannedObjectMembers(output, false)
}

func plannedObjectMembers(output JSONOutput, deferValues bool) ([]jsonOutputField, error) {
	if output.node != nil {
		if !output.node.object {
			return nil, fmt.Errorf("expected JSON object")
		}
		if output.node.hasCanonicalKeys {
			if output.node.hasSortedFields {
				return output.node.directFields(), nil
			}
			fields := slices.Clone(output.node.directFields())
			slices.SortFunc(fields, func(a, b jsonOutputField) int { return cmp.Compare(a.key, b.key) })
			return fields, nil
		}
		// Reading an encoded object folds repeated decoded keys before merge's
		// collision policy runs. Core maps may contain distinct invalid UTF-8
		// keys that encode to the same spelling; preserve last-wins and order.
		fields := make(map[string]JSONOutput, len(output.node.directFields()))
		for _, field := range output.node.directFields() {
			fields[coreJSONKey(field.key)] = field.value
		}
		return JSONObject(fields).node.fields, nil
	}
	if !deferValues {
		return output.value.readOutputFields(nil, false)
	}
	var builder objectFieldBuilder
	if _, err := output.value.scanObjectFields(&valueReader{isBorrowed: true}, &builder); err != nil {
		return nil, err
	}
	return builder.selectOutputFields(nil, false, true), nil
}

func plannedArrayItems(output JSONOutput) ([]JSONOutput, error) {
	if output.node != nil {
		if output.node.object {
			return nil, fmt.Errorf("expected an array")
		}
		return output.node.directItems(), nil
	}
	if !output.value.IsArray() {
		return nil, fmt.Errorf("expected an array")
	}
	values, err := output.value.readArrayWithin(&valueReader{})
	if err != nil {
		return nil, err
	}
	items := make([]JSONOutput, len(values))
	for index, value := range values {
		items[index] = JSONLeaf(value)
	}
	return items, nil
}

func concatPlannedArrays(operands []plannedOutput, nodeLimit int, cache *semanticCache) (plannedOutput, error) {
	node := &jsonOutputNode{}
	bytes := 2
	for _, operand := range operands {
		items, err := newScalarArrayReader(operand.output)
		if err != nil {
			return plannedOutput{}, err
		}
		for item, more := items.next(); more; item, more = items.next() {
			bytes += appendPlannedItem(node, plannedOutput{item, normalizedOutputBytes(item)}, cache)
		}
		if node.itemCount() > nodeLimit {
			return plannedOutput{}, resourceFailure("evaluation", "nodes", nodeLimit, node.itemCount())
		}
	}
	output := JSONOutput{node: node}
	return plannedOutput{output, bytes}, nil
}

func normalizedOutputBytes(output JSONOutput) int {
	if output.node == nil {
		if output.embeddedRoot {
			facts := output.leafFacts
			if facts == nil {
				measured, _ := scanDocumentLeaf(output.value.raw, unlimitedDocumentLeafLimits, "", nil, EngineRegion{})
				facts = &measured
			}
			if facts.codecBytes {
				return len(compactValueString(output.value.raw))
			}
			return facts.compact
		}
		return output.value.Len()
	}
	node := output.node
	if node.encodedBytes != 0 {
		return node.encodedBytes
	}
	bytes, count := 2, node.itemCount()
	if node.object {
		count = len(node.directFields())
		for _, field := range node.directFields() {
			bytes += jsonStringBytes(field.key) + 1 + normalizedOutputBytes(field.value)
		}
	} else {
		for index := range count {
			bytes += normalizedOutputBytes(node.itemAt(index))
		}
	}
	return bytes + max(0, count-1)
}

// --- plan_core.go ---

//go:generate go run -tags=coreplan_bootstrap ../internal/coreplan

const coreDirectDecodeBytes = 4 << 10

// Generated readers complete every child before publishing the parent. Record
// its size once; each later logical occurrence still pays the same full budget.
func finishCoreOutput(node *jsonOutputNode) JSONOutput {
	output := JSONOutput{node: node}
	node.encodedBytes = normalizedOutputBytes(output)
	return output
}

// Wire capture alone establishes provenance. Explicit source indexes retain
// that receipt with owned JSON; ordinary serialization or reconstruction cannot
// create it. Immutable reads preserve existing tags.
type coreOriginTag uint8

const (
	capturedNativeOrigin coreOriginTag = iota + 1
	capturedProvenanceOrigin
)

type untrustedCoreOriginError struct{ kind string }

type coreFieldWriteError struct {
	field jsonOutputField
	cause error
}

func (err *coreFieldWriteError) Error() string { return err.cause.Error() }
func (err *coreFieldWriteError) Unwrap() error { return err.cause }

func (err *untrustedCoreOriginError) Error() string {
	if err.kind == "Provenance" {
		return "Provenance in a package decoder must come from capture_native or capture_source"
	}
	return err.kind + " in a package decoder must come from capture_native"
}

func requireCoreOrigin(output JSONOutput, reader *valueReader, origin coreOriginTag) error {
	if reader == nil || !reader.requireCapturedOrigins || output.node != nil && output.node.origin == origin {
		return nil
	}
	kind := "Native"
	if origin == capturedProvenanceOrigin {
		kind = "Provenance"
	}
	return &untrustedCoreOriginError{kind: kind}
}

func capturedCoreReader(output JSONOutput) *valueReader {
	reader := coreOutputReader(output, nil)
	if reader == nil {
		reader = &valueReader{minimumSharedBytes: requestViewMinBytes}
	}
	reader.requireCapturedOrigins = true
	return reader
}

// decodeCoreOutput writes a completed plan directly into the closed core model.
// A rejected write may materialize once to recover the contract decoder's exact
// diagnostic. That result can never turn failure into success or rerun a mapping.
func decodeCoreOutput[T any](output JSONOutput, write func(JSONOutput, *T, *valueReader) error) (*T, error) {
	return decodeCoreOutputWithin(output, write, nil)
}

func decodeCoreOutputWithin[T any](output JSONOutput, write func(JSONOutput, *T, *valueReader) error, reader *valueReader) (*T, error) {
	var result T
	// A small raw leaf already has JSON bytes. The contract decoder consumes it
	// once without building the temporary field/index views needed by the large
	// borrowed writer. Constructed plans still write directly into the core.
	if (reader == nil || !reader.requireCapturedOrigins) && output.node == nil && output.value.Len() > 0 && output.value.Len() <= coreDirectDecodeBytes {
		if err := decodeContract(output.value.Bytes(), &result); err != nil {
			return nil, err
		}
		return &result, nil
	}
	if err := write(output, &result, reader); err != nil {
		var originError *untrustedCoreOriginError
		if errors.As(err, &originError) {
			return nil, err
		}
		if (reader == nil || !reader.requireCapturedOrigins) && output.node == nil && !output.value.IsZero() {
			if exact := decodeContractText(output.value.raw, new(T)); exact != nil {
				return nil, exact
			}
			return nil, fmt.Errorf("core output writer rejected a valid contract: %w", err)
		}
		fieldFailure, isFieldFailure := err.(*coreFieldWriteError)
		if _, isResponse := any(&result).(*Response); isResponse && isFieldFailure {
			return nil, decodeCoreRejectedField[T](fieldFailure)
		}
		if _, isRequest := any(&result).(*Request); isRequest && isFieldFailure && fieldFailure.field.key == "content" {
			if exact := decodeRejectedRequestContent(fieldFailure.field.value); exact != nil {
				return nil, exact
			}
		}
		value, encodingErr := output.Encode(context.Background())
		if encodingErr != nil {
			return nil, encodingErr
		}
		var original T
		if contractErr := decodeContract(value.Bytes(), &original); contractErr != nil {
			if isFieldFailure && strings.HasPrefix(contractErr.Error(), "json: unknown field ") {
				return nil, decodeCoreRejectedField[T](fieldFailure)
			}
			return nil, contractErr
		}
		return nil, fmt.Errorf("core output writer rejected a valid contract: %w", err)
	}
	return &result, nil
}

func decodeRejectedRequestContent(output JSONOutput) error {
	items, err := coreArrayItems(output)
	if err != nil {
		return nil
	}
	for _, item := range items {
		value, err := item.Encode(context.Background())
		if err != nil {
			return err
		}
		if err := decodeContractText(value.raw, new(Node)); err != nil {
			return err
		}
	}
	return nil
}

func decodeCoreRejectedField[T any](failure *coreFieldWriteError) error {
	field := failure.field
	fragment, err := JSONObject(map[string]JSONOutput{field.key: field.value}).Encode(context.Background())
	if err != nil {
		return err
	}
	if err := decodeContractText(fragment.raw, new(T)); err != nil {
		return err
	}
	return fmt.Errorf("core output writer rejected a valid contract: %w", failure)
}

// A raw subtree can back every nested field. Keep its sharing threshold through
// the whole write; resetting it per container lets small descendants pin a much
// larger ancestor. Constructed output leaves retain their own ownership boundary.
func coreOutputReader(output JSONOutput, reader *valueReader) *valueReader {
	if reader == nil && output.node == nil {
		return requestValueReader(output.value)
	}
	// The provenance context starts on a constructed plan. Preserve the original
	// ownership threshold when a later raw subtree introduces a large root.
	if output.node == nil && reader != nil && !reader.detachFragments && !reader.isBorrowed && reader.requireCapturedOrigins && reader.index == nil && output.value.Len() >= requestViewMinBytes {
		root := requestValueReader(output.value)
		root.requireCapturedOrigins = true
		root.ownedUsage, root.usageTrace, root.usageRegion = reader.ownedUsage, reader.usageTrace, reader.usageRegion
		return root
	}
	return reader
}

func coreOutputIsNull(output JSONOutput) bool {
	return output.node == nil && output.value.IsNull()
}

func coreObjectFields(output JSONOutput) ([]jsonOutputField, error) {
	iterator, err := newCoreObjectIterator(output)
	if err != nil {
		return nil, err
	}
	if iterator.raw == "" {
		return iterator.fields, nil
	}
	var fields []jsonOutputField
	for {
		field, hasField, err := iterator.next()
		if err != nil || !hasField {
			return fields, err
		}
		if iterator.raw != "" {
			field.key = strings.Clone(field.key)
		}
		fields = append(fields, field)
	}
}

// Core struct decoding merges repeated objects in wire order. Keep that order
// without an AST or field table; only writes into retained Core values detach.
type coreObjectIterator struct {
	fields   []jsonOutputField
	raw      string
	offset   int
	embedded bool
}

func newCoreObjectIterator(output JSONOutput) (coreObjectIterator, error) {
	if output.node != nil {
		if !output.node.object {
			return coreObjectIterator{}, fmt.Errorf("expected core object")
		}
		return coreObjectIterator{fields: output.node.directFields()}, nil
	}
	if !output.value.IsObject() {
		return coreObjectIterator{}, fmt.Errorf("expected core object")
	}
	raw := strings.TrimSpace(output.value.raw)
	return coreObjectIterator{raw: raw, offset: skipJSONSpace(raw, 1), embedded: output.embeddedRoot}, nil
}

func (iterator *coreObjectIterator) next() (jsonOutputField, bool, error) {
	if iterator.raw == "" {
		if iterator.offset == len(iterator.fields) {
			return jsonOutputField{}, false, nil
		}
		field := iterator.fields[iterator.offset]
		iterator.offset++
		return field, true, nil
	}
	raw, offset := iterator.raw, iterator.offset
	if raw[offset] == '}' {
		return jsonOutputField{}, false, nil
	}
	end := jsonStringEnd(raw, offset)
	key := raw[offset+1 : end-1]
	if strings.Contains(key, `\`) || !utf8.ValidString(key) {
		var err error
		key, err = decodeObjectKey(raw[offset:end])
		if err != nil {
			return jsonOutputField{}, false, err
		}
	}
	offset = skipJSONSpace(raw, skipJSONSpace(raw, end)+1)
	end = jsonValueEnd(raw, offset)
	field := jsonOutputField{key: key, value: JSONLeaf(Value{raw: raw[offset:end]})}
	field.value.embeddedRoot = iterator.embedded
	offset = skipJSONSpace(raw, end)
	if raw[offset] == ',' {
		offset = skipJSONSpace(raw, offset+1)
	}
	iterator.offset = offset
	return field, true, nil
}

func coreArrayItems(output JSONOutput) ([]JSONOutput, error) {
	if output.node != nil {
		if output.node.object {
			return nil, fmt.Errorf("expected core array")
		}
		return output.node.directItems(), nil
	}
	if !output.value.IsArray() {
		return nil, fmt.Errorf("expected core array")
	}
	values, err := output.value.readArrayWithin(&valueReader{})
	if err != nil {
		return nil, err
	}
	items := make([]JSONOutput, len(values))
	for index, value := range values {
		items[index] = JSONLeaf(value)
	}
	return items, nil
}

func writeCoreArray[T any](output JSONOutput, target *[]T, reader *valueReader, write func(JSONOutput, *T, *valueReader) error) error {
	if coreOutputIsNull(output) {
		*target = nil
		return nil
	}
	size, err := countPlannedArray(output)
	if err != nil {
		return fmt.Errorf("expected core array")
	}
	items, err := newScalarArrayReader(output)
	if err != nil {
		return err
	}
	reader = coreOutputReader(output, reader)
	*target = make([]T, size)
	for index := range size {
		item, _ := items.next()
		if err := write(item, &(*target)[index], reader); err != nil {
			return err
		}
	}
	return nil
}

func writeCoreScalar[T any](output JSONOutput, target *T) error {
	if output.node != nil {
		return fmt.Errorf("expected core scalar")
	}
	return numberValueDecoder.UnmarshalFromString(output.value.raw, target)
}

func assignCoreValue(output JSONOutput, target *Value, reader *valueReader) error {
	if output.IsZero() {
		return fmt.Errorf("absent JSON value requires omission")
	}
	if output.node != nil {
		value, err := output.Encode(context.Background())
		*target = value
		return err
	}
	*target = output.value
	if output.embeddedRoot && (output.leafFacts == nil || !output.leafFacts.stable) {
		target.raw = compactValueString(target.raw)
		if spanIdentity(target.raw) != spanIdentity(output.value.raw) {
			return nil
		}
	}
	if reader != nil {
		target.raw = reader.fragment(target.raw)
	} else if target.Len() < requestViewMinBytes {
		target.raw = strings.Clone(target.raw)
	}
	return nil
}

func assignCoreUsageValue(output JSONOutput, target *Value, reader *valueReader) error {
	if reader == nil || reader.ownedUsage == nil {
		return assignCoreValue(output, target, &valueReader{detachFragments: true})
	}
	if output.node == nil && (!output.embeddedRoot || output.leafFacts != nil && output.leafFacts.stable) {
		if owned, found := (*reader.ownedUsage).find(output.value); found {
			*target = owned
			return nil
		}
	}
	selected := *reader
	selected.trace, selected.region = reader.usageTrace, reader.usageRegion
	selected.detachFragments = true
	if err := assignCoreValue(output, target, &selected); err != nil {
		return err
	}
	if output.node == nil && spanIdentity(output.value.raw) == spanIdentity(target.raw) {
		return nil
	}
	if *reader.ownedUsage == nil {
		*reader.ownedUsage = new(usageValueSpans)
	}
	(*reader.ownedUsage).remember(*target)
	return nil
}

func coreJSONKey(key string) string {
	if !utf8.ValidString(key) {
		return string([]rune(key))
	}
	return key
}

func ownCoreMapKey(key string) string { return strings.Clone(coreJSONKey(key)) }

func foldedCoreField(key string, fields []string) string {
	key = coreJSONKey(key)
	for _, field := range fields {
		if len(key) != len(field) {
			continue
		}
		isMatch := true
		for index := range len(key) {
			character := key[index]
			if character >= 'A' && character <= 'Z' {
				character += 'a' - 'A'
			}
			expected := field[index]
			if expected >= 'A' && expected <= 'Z' {
				expected += 'a' - 'A'
			}
			if character != expected {
				isMatch = false
				break
			}
		}
		if isMatch {
			return field
		}
	}
	return ""
}

func unknownCoreField(key string) error {
	return fmt.Errorf("unknown core field %q", key)
}

func coreArrayIndex(key string, length int) (int, error) {
	index, err := strconv.Atoi(key)
	if err != nil || index < 0 || strconv.Itoa(index) != key {
		return 0, fmt.Errorf("invalid array index in JSON pointer")
	}
	if index >= length {
		return -1, nil
	}
	return index, nil
}

func readCoreLeaf(value Value, pointer []string, cache *semanticCache) (JSONOutput, error) {
	if value.IsZero() {
		return JSONOutput{}, fmt.Errorf("absent JSON value requires omission")
	}
	reader := valueReader{minimumSharedBytes: minimumSharedValueBytes(value.Len())}
	selected, err := readValuePointerWithin(value, pointer, &reader)
	if err != nil || selected.IsZero() {
		return JSONOutput{}, err
	}
	selected = cache.normalize(selected)
	return JSONLeaf(selected), nil
}

func readCoreScalar(value Value, pointer []string) (JSONOutput, error) {
	if len(pointer) != 0 {
		return JSONOutput{}, fmt.Errorf("JSON pointer traverses a scalar")
	}
	return JSONLeaf(value), nil
}

func selectNullCoreObject(pointer []string) (Object, bool, error) {
	if len(pointer) != 0 {
		return nil, false, fmt.Errorf("JSON pointer traverses a scalar")
	}
	return nil, true, nil
}

func coreInteger(value int64) Value { return Value{raw: strconv.FormatInt(value, 10)} }

func coreBoolean(value bool) Value {
	if value {
		return Value{raw: "true"}
	}
	return Value{raw: "false"}
}

// Invalid UTF-8 map keys are normalized by JSON encoding. Preserve its sorted
// key order and last decoded occurrence when selecting through the virtual view.
func coreMapKey[V any](values map[string]V, selected string) (string, bool) {
	hasInvalidKey := false
	for key := range values {
		if !utf8.ValidString(key) {
			hasInvalidKey = true
			break
		}
	}
	if !hasInvalidKey {
		_, ok := values[selected]
		return selected, ok
	}
	key, found := "", false
	for _, candidate := range sortedKeys(values) {
		if coreJSONKey(candidate) == selected {
			key, found = candidate, true
		}
	}
	return key, found
}

// --- plan_core_origin.go ---

func packageCoreInputType(direction Direction) reflect.Type {
	switch direction {
	case EncodeRequest:
		return reflect.TypeFor[Request]()
	case EncodeResponse:
		return reflect.TypeFor[Response]()
	case EncodeEvent, EncodeUpstreamEvent:
		return reflect.TypeFor[Event]()
	}
	return nil
}

// Types here certify reads from the original core, not JSON shape inference.
// Opaque payloads stop traversal even when they contain fields named native.
func coreTypeAtPointer(root reflect.Type, pointer []string) reflect.Type {
	root = coreValueType(root)
	for _, key := range pointer {
		if root == nil {
			return nil
		}
		switch root.Kind() {
		case reflect.Struct:
			var selected reflect.Type
			for index := range root.NumField() {
				field := root.Field(index)
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				if field.IsExported() && name != "-" && name == key {
					selected = field.Type
					break
				}
			}
			root = selected
		case reflect.Slice:
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 || strconv.Itoa(index) != key {
				return nil
			}
			root = root.Elem()
		default:
			return nil
		}
		root = coreValueType(root)
	}
	return root
}

func coreValueType(value reflect.Type) reflect.Type {
	for value != nil && value.Kind() == reflect.Pointer {
		value = value.Elem()
	}
	if value == reflect.TypeFor[Value]() || value != nil && value.Kind() == reflect.Map {
		return nil
	}
	return value
}

func coreArrayElement(value reflect.Type) reflect.Type {
	if value == nil || value.Kind() != reflect.Slice {
		return nil
	}
	return coreValueType(value.Elem())
}

func (expression *compiledExpression) inheritCoreType() {
	switch expression.op {
	case "let", "remember", "with_index", "visit", "with_input":
		expression.coreType = expression.body.coreType
	case "filter", "sort":
		if coreArrayElement(expression.source.coreType) != nil {
			expression.coreType = expression.source.coreType
		}
	case "group_runs":
		if coreArrayElement(expression.source.coreType) != nil {
			expression.coreType = reflect.SliceOf(expression.source.coreType)
		}
	case "map":
		if expression.body.coreType != nil {
			expression.coreType = reflect.SliceOf(expression.body.coreType)
		}
	case "flatmap":
		if coreArrayElement(expression.body.coreType) != nil {
			expression.coreType = expression.body.coreType
		}
	case "if":
		expression.coreType = coreBranchType(expression.then, expression.otherwise)
	}
}

func coreBranchType(first, second *compiledExpression) reflect.Type {
	if first == nil || second == nil {
		return nil
	}
	if first.coreType == second.coreType {
		return first.coreType
	}
	// An empty alternative cannot introduce a constructed array member.
	for _, branch := range [][2]*compiledExpression{{first, second}, {second, first}} {
		original, empty := branch[0], branch[1]
		if coreArrayElement(original.coreType) != nil && empty.isEmptyArray() {
			return original.coreType
		}
	}
	return nil
}

func (expression *compiledExpression) isEmptyArray() bool {
	if expression.op == "array" {
		return len(expression.items) == 0
	}
	if expression.op != "literal" || !expression.value.IsArray() {
		return false
	}
	items, _ := expression.value.readArray()
	return len(items) == 0
}

// --- plan_data_uri.go ---

const (
	dataURIPrefix       = "data:"
	dataURIBase64Suffix = ";base64"
)

func splitDataURI(source JSONOutput) (JSONOutput, error) {
	uri, err := readPlannedString(source)
	if err != nil {
		return JSONOutput{}, err
	}
	content, hasPrefix := strings.CutPrefix(uri, dataURIPrefix)
	if !hasPrefix {
		return JSONObject(map[string]JSONOutput{"kind": JSONLeaf(StringValue("other"))}), nil
	}
	metadata, payload, hasSeparator := strings.Cut(content, ",")
	if !hasSeparator || !strings.HasSuffix(metadata, dataURIBase64Suffix) {
		return JSONObject(map[string]JSONOutput{"kind": JSONLeaf(StringValue("data"))}), nil
	}
	// Owned JSON strings let a retained MIME field release the original URI.
	return JSONObject(map[string]JSONOutput{
		"kind": JSONLeaf(StringValue("base64")),
		"mime": JSONLeaf(StringValue(strings.TrimSuffix(metadata, dataURIBase64Suffix))),
		"data": JSONLeaf(StringValue(payload)),
	}), nil
}

// --- plan_delivered_item.go ---

func (runtime evaluationRuntime) deliveredItems() (*packageStreamValidation, error) {
	state := runtime.outputStream
	if state == nil {
		return nil, nil
	}
	if state.hasRejectedFrame || state.frameNumber != state.deliveredFrameNumber {
		return nil, fmt.Errorf("item continuation requires completely delivered output state")
	}
	return state, nil
}

func (runtime evaluationRuntime) deliveredItem(namespace, id string) (*wireEntityState, *TextTracker, error) {
	state, err := runtime.deliveredItems()
	if err != nil || state == nil {
		return nil, nil, err
	}
	slot, exists := state.contract.namespaceSlots[namespace]
	if !exists {
		return nil, nil, fmt.Errorf("unknown delivered namespace %q", namespace)
	}
	item := state.entities[slot][id]
	if item == nil {
		return nil, nil, nil
	}
	return item, &item.text, nil
}

func (expression *expressionOperands) readDeliveredItem(state evaluation, selected plannedOutput) (plannedOutput, error) {
	id, err := readPlannedString(selected.output)
	if err != nil {
		return plannedOutput{}, err
	}
	item, _, err := state.runtime.deliveredItem(expression.streamNamespace, id)
	if err == nil && state.runtime.outputStream != nil {
		state.budget.hasReadOutputStream = true
	}
	if err != nil || item == nil {
		return plannedOutput{}, err
	}
	contract := state.runtime.outputStream.contract
	definition := contract.entities[item.definition]
	fields := map[string]JSONOutput{
		"entity": JSONLeaf(StringValue(definition.name)), "payload": JSONLeaf(StringValue(definition.payload)), "isFinished": JSONLeaf(coreBoolean(item.isFinished)),
	}
	if contract.namespaces[definition.namespace].keyType == IntegerType {
		index, _ := strconv.ParseInt(id, 10, 64)
		fields["index"] = JSONLeaf(coreInteger(index))
	}
	if item.parent != nil {
		parentDefinition := contract.entities[item.parent.definition]
		fields["parent"] = JSONObject(map[string]JSONOutput{"namespace": JSONLeaf(StringValue(contract.namespaces[parentDefinition.namespace].name)), "key": JSONLeaf(StringValue(item.parent.key))})
	}
	if item.hasOrdinal {
		fields["ordinal"] = JSONLeaf(coreInteger(item.ordinal))
	}
	if !item.properties.IsZero() {
		fields["properties"] = JSONLeaf(item.properties)
	}
	if len(item.identities) > 0 {
		identities := make(map[string]JSONOutput, len(item.identities))
		for slot, identity := range item.identities {
			if identity != "" {
				identities[definition.identities[slot].name] = JSONLeaf(StringValue(identity))
			}
		}
		fields["identities"] = JSONObject(identities)
	}
	output := JSONObject(fields)
	return plannedOutput{output: output, bytes: normalizedOutputBytes(output)}, nil
}

func (expression *expressionOperands) selectDeliveredContinuation(state evaluation, keyOutput, idOutput plannedOutput) (string, *wireEntityState, error) {
	key, err := readPlannedString(keyOutput.output)
	if err != nil {
		return "", nil, err
	}
	id, err := readPlannedString(idOutput.output)
	if err != nil {
		return "", nil, err
	}
	item, _, err := state.runtime.deliveredItem(expression.streamNamespace, id)
	if err != nil {
		return "", nil, err
	}
	if state.runtime.outputStream != nil {
		state.budget.hasReadOutputStream = true
	}
	if item == nil || item.isFinished {
		return "", nil, fmt.Errorf("continuation requires an open delivered entity")
	}
	return key, item, nil
}

func (expression *expressionOperands) resumeDeliveredText(state evaluation, keyOutput, idOutput plannedOutput) (plannedOutput, error) {
	key, item, err := expression.selectDeliveredContinuation(state, keyOutput, idOutput)
	if err != nil {
		return plannedOutput{}, err
	}
	if state.runtime.outputStream.contract.entities[item.definition].payload != "text" {
		return plannedOutput{}, fmt.Errorf("text continuation requires a text entity")
	}
	transaction := state.streamTransaction
	channel := streamTrackKey{channel: expression.trackerName, item: key}
	if transaction.textUpdates[channel] != nil || transaction.primitives().texts[channel] != nil {
		return plannedOutput{}, fmt.Errorf("text tracker already has a prefix")
	}
	copy, err := cloneTextTracker(&item.text)
	if err != nil {
		return plannedOutput{}, err
	}
	if err := transaction.reserveTrackChannel(key); err != nil {
		return plannedOutput{}, err
	}
	if transaction.textUpdates == nil {
		transaction.textUpdates = make(map[streamTrackKey]*pendingStreamText)
	}
	transaction.textUpdates[channel] = &pendingStreamText{tracker: copy}
	return plannedOutput{}, nil
}

func (expression *expressionOperands) resumeDeliveredTool(state evaluation, keyOutput, idOutput plannedOutput) (plannedOutput, error) {
	key, item, err := expression.selectDeliveredContinuation(state, keyOutput, idOutput)
	if err != nil {
		return plannedOutput{}, err
	}
	definition := state.runtime.outputStream.contract.entities[item.definition]
	if definition.payload != "json" || definition.isArray {
		return plannedOutput{}, fmt.Errorf("tool continuation requires a JSON entity")
	}
	transaction := state.streamTransaction
	channel := streamTrackKey{channel: expression.trackerName, item: key}
	if transaction.toolUpdates[channel] != nil || transaction.primitives().tools[channel] != nil {
		return plannedOutput{}, fmt.Errorf("tool tracker already has a prefix")
	}
	prefix := item.json.String()
	if err := transaction.checkRetainedBytes(len(prefix)); err != nil {
		return plannedOutput{}, err
	}
	transaction.toolBufferDelta += len(prefix)
	if err := transaction.reserveTrackChannel(key); err != nil {
		return plannedOutput{}, err
	}
	// Snapshots and completion need the JSON prefix. Acquire it once when
	// semantic rendering starts; later native frames update this same tracker.
	tool := &streamTrackedTool{kind: JSONInput, emitted: len(prefix), isPlaceholder: item.isPlaceholder}
	tool.input.WriteString(prefix)
	tool.text.Append(prefix)
	if transaction.toolUpdates == nil {
		transaction.toolUpdates = make(map[streamTrackKey]*pendingStreamTool)
	}
	transaction.toolUpdates[channel] = &pendingStreamTool{tool: tool, kind: JSONInput, emitted: len(prefix), retainedBytes: len(prefix)}
	return plannedOutput{}, nil
}

func cloneTextTracker(tracker *TextTracker) (*TextTracker, error) {
	return tracker.Clone()
}

// --- plan_encode.go ---

func preparePlannedCoreEncoding(ctx context.Context, compiled *Compiled, direction Direction, input any, options EvaluationContext) (evaluation, Limits, *provenanceReadMemo, error) {
	semanticBudget := DefaultLimits()
	if isRequestDirection(direction) {
		semanticBudget = requestLimits(ctx, semanticBudget, false)
	}
	// This is EncodeSemantic's original boundary, before execution cancellation
	// or the target mapping's potentially smaller request budget.
	inputLimits, outputLimits, workLimits := compiled.mappingLimits(ctx, direction)
	size, err := documentMetricsOwner(ctx).measureSemanticValueWithCache(input, semanticLimits(semanticBudget), &workLimits)
	if err != nil {
		return evaluation{}, Limits{}, nil, err
	}
	fail := func(err error) (evaluation, Limits, *provenanceReadMemo, error) {
		return evaluation{}, Limits{}, nil, compiled.mappingError(direction, err)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// The caller owns input throughout this synchronous encode; no mapping has
	// run yet. Reuse complete counts only to prove that the next budget fits.
	if !size.fits(inputLimits) {
		if err := checkDocumentMapping(ctx, input, inputLimits, "mapping_input"); err != nil {
			return fail(err)
		}
	}
	if event, ok := input.(*Event); ok && direction == EncodeEvent {
		if err := compiled.checkSemanticEventRanges(ctx, direction, event, options); err != nil {
			return evaluation{}, Limits{}, nil, err
		}
	}
	contextValue, err := EncodeValue(options.Values)
	if err != nil {
		return fail(err)
	}
	cache := size.cache
	read, provenance := createCoreInputReader(input, direction, cache)
	reader := valueReader{minimumSharedBytes: minimumSharedValueBytes(size.maxRawBytes), canGrowThreshold: true}
	state := evaluation{ctx: ctx, context: contextValue, runtime: bindEvaluationRuntime(compiled, direction, options), streamSlots: options.packageTransaction.values(), streamTransaction: options.packageTransaction, inputReader: read, rootReader: read, valueReader: &reader, budget: &evaluationBudget{limits: workLimits, stepLimit: compiled.limits.Nodes}}
	state.coreRequest, _ = input.(*Request)
	state.coreDocument = input
	state.cache = cache
	state.coreReader = coreReadContext{cache: cache, provenance: provenance}
	state.useCoreSlots = true
	state.nativeRegions = options.nativeRegions

	if err := compiled.preparePackageState(direction, state, inputLimits, options, provenance); err != nil {
		provenance.release()
		return fail(err)
	}
	state.nativeRegions = nil
	state.native = compiled.newNativeEvaluation(ctx, direction, options)

	return state, outputLimits, provenance, nil
}

func createCoreInputReader(input any, direction Direction, cache *semanticCache) (func([]string) (JSONOutput, error), *provenanceReadMemo) {
	switch document := input.(type) {
	case *Request:
		return func(pointer []string) (JSONOutput, error) {
			return readCoreRequestOutput(document, pointer, cache)
		}, nil
	case *Event:
		return func(pointer []string) (JSONOutput, error) {
			return readCoreEventOutput(document, pointer, cache)
		}, nil
	case *Response:
		var provenance *provenanceReadMemo
		if direction == EncodeResponse {
			provenance = &provenanceReadMemo{}
		}
		reader := coreReadContext{cache: cache, provenance: provenance}
		return func(pointer []string) (JSONOutput, error) {
			return reader.readResponsePointer(document, pointer)
		}, provenance
	default:
		return func([]string) (JSONOutput, error) {
			return JSONOutput{}, fmt.Errorf("core input plan requires a request, response or event")
		}, nil
	}
}

func encodePlannedCore(ctx context.Context, compiled *Compiled, direction Direction, input any, options EvaluationContext) (Value, error) {
	state, outputLimits, provenance, err := preparePlannedCoreEncoding(ctx, compiled, direction, input, options)
	if err != nil {
		return Value{}, err
	}
	if provenance != nil {
		defer provenance.release()
	}
	return emitPlannedCore(ctx, compiled, direction, input, options, state, outputLimits)
}

func emitPlannedCore(ctx context.Context, compiled *Compiled, direction Direction, input any, options EvaluationContext, state evaluation, outputLimits Limits) (Value, error) {
	mapping := compiled.mappings[direction]
	state.observeDocument(ctx, direction)
	bindNativeRegions(&state, options.nativeRegions)
	if state.nativeRegions != nil && !state.nativeRegions.isBaseline {
		state.nativeRegions.outputLimits = outputLimits
	}
	return emitCoreMapping(ctx, compiled, direction, mapping, input, options, state, outputLimits)
}

func bindNativeRegions(state *evaluation, replay *nativeRegionReplay) {
	if replay != nil {
		state.nativeRegions = replay
		if !replay.isBaseline {
			replay.context, replay.runtime, replay.native = state.context, state.runtime, state.native
			replay.workLimits = state.budget.limits
		} else if replay.workLimits != state.budget.limits {
			state.nativeRegions = nil
		}
	}
}

func encodeNativeBaseline(ctx context.Context, compiled *Compiled, direction Direction, input any, options EvaluationContext, original, current Value, policy NativePolicy, limits Limits) (Value, Value, wireEmissionProof, error) {
	state, outputLimits, provenance, err := preparePlannedCoreEncoding(ctx, compiled, direction, input, options)
	if err != nil {
		return Value{}, Value{}, wireEmissionProof{}, err
	}
	if provenance != nil {
		defer provenance.release()
	}
	mapping := compiled.mappings[direction]
	state.observeDocument(ctx, direction)
	bindNativeRegions(&state, options.nativeRegions)
	if state.nativeRegions != nil {
		if state.cache == nil {
			state.cache = &semanticCache{limits: state.budget.limits}
		}
		state.nativeRegions.seedCache(state.cache)
	}
	meter := valueTokenMeter{limits: outputLimits, domain: "mapping_output"}
	pending, err := buildCheckedWireEmission(mapping, state, &meter, compiled.wireOutputSchema(direction), current)
	if err != nil {
		return Value{}, Value{}, wireEmissionProof{}, compiled.mappingError(direction, err)
	}
	if options.nativeRegions.reused != 0 {
	}
	if pending.canUseNativeRanges(mapping, compiled.wireContracts[direction], outputLimits) {
		validator := compiled.wireContracts[direction].contextValidator.(*specWireValidator)
		if validator.checkNativeBaselineAssertions(ctx, direction, pending.parts, current, outputLimits, options.nativeRegions.outputLimits) {
			if result, proof := pending.parts.reconcileFields(ctx, direction, original, current, policy, limits, validator.schema); !result.IsZero() {
				return Value{}, result, proof, nil
			}
		}
	}
	before, err := finishCoreMapping(ctx, compiled, direction, mapping, input, options, state, outputLimits, pending)
	return before, Value{}, wireEmissionProof{}, err
}

func emitCoreMapping(ctx context.Context, compiled *Compiled, direction Direction, mapping compiledMapping, input any, options EvaluationContext, state evaluation, outputLimits Limits) (Value, error) {
	meter := valueTokenMeter{limits: outputLimits, domain: "mapping_output"}
	schema := compiled.wireOutputSchema(direction)
	var pending pendingWireEmission
	var err error
	if state.acceptsVMTape() && options.matchingWireOutput.IsZero() {
		var owner *EvaluationState
		if direction == EncodeEvent || direction == EncodeUpstreamEvent {
			owner = options.State
		}
		reserve := 0
		if req, ok := input.(*Request); ok && req != nil && req.Native != nil {
			reserve = req.Native.Value.Len()
		} else if resp, ok := input.(*Response); ok && resp != nil && resp.Native != nil {
			reserve = resp.Native.Value.Len()
		}
		pending, err = buildSlotWireEmission(mapping, state, &meter, schema, owner, reserve)
	} else {
		pending, err = buildCheckedWireEmission(mapping, state, &meter, schema, options.matchingWireOutput)
	}
	if err != nil {
		return Value{}, compiled.mappingError(direction, err)
	}
	return finishCoreMapping(ctx, compiled, direction, mapping, input, options, state, outputLimits, pending)
}

func finishCoreMapping(ctx context.Context, compiled *Compiled, direction Direction, mapping compiledMapping, input any, options EvaluationContext, state evaluation, outputLimits Limits, pending pendingWireEmission) (Value, error) {
	fail := func(err error) (Value, error) { return Value{}, compiled.mappingError(direction, err) }
	if err := options.packageTransaction.resolveDispositions(); err != nil {
		return fail(err)
	}
	output, err := pending.materializeBounded(ctx, options.matchingWireOutput, outputLimits)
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

	if err := compiled.finishWrittenPackage(ctx, direction, output, outputLimits, pending.parts.wireProof(outputLimits)); err != nil {
		return fail(err)
	}

	if state.budget.hasReadOutputStream && direction == EncodeEvent {
		event := input.(*Event)
		target := compiled.target(direction, options)
		if compiled.native.Preserve && event.Native != nil && CanPreserveNative(event.Native.Source, target) {
			// Keep the original provenance and resource errors ahead of this
			// unsupported combination. Never drop Native to make it encode.
			if _, err := ReplayNative(*event.Native, target, nil, compiled.wireLimits(ctx, direction)); err != nil {
				return fail(err)
			}
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			return fail(IssuesError([]ConversionIssue{{Code: UnsupportedNative, Severity: SeverityError, Protocol: compiled.identity, Direction: direction,
				Stage: "preserve", Path: "/native", Reason: "output stream metadata cannot be combined with automatic native reconciliation without declared dynamic field ownership"}}))
		}
	}
	if err := options.packageTransaction.stage(state, true); err != nil {
		return fail(err)
	}
	return output, nil
}

func (compiled *Compiled) checkNativeEventEffects(ctx context.Context, direction Direction, event Event, options EvaluationContext) error {
	if err := compiled.checkSemanticEventRanges(ctx, direction, &event, options); err != nil {
		return err
	}
	inputLimits, _, workLimits := compiled.mappingLimits(ctx, direction)
	fail := func(err error) error { return compiled.runtimeError(direction, compiled.mappingError(direction, err)) }
	contextValue, err := EncodeValue(options.Values)
	if err != nil {
		return fail(err)
	}
	read := func(pointer []string) (JSONOutput, error) { return readCoreEventOutput(&event, pointer, nil) }
	state := evaluation{ctx: ctx, context: contextValue, inputReader: read, rootReader: read, runtime: bindEvaluationRuntime(compiled, direction, options), streamSlots: options.packageTransaction.values(), streamTransaction: options.packageTransaction,
		budget: &evaluationBudget{limits: workLimits, stepLimit: compiled.limits.Nodes}}
	state.coreDocument = &event
	if err := compiled.checkPackageEffects(direction, state, inputLimits, options.Diagnostics, nil); err != nil {
		return fail(err)
	}
	if observer := compiled.mappings[direction].streamObserver; observer.isBound() {
		if observer.executable.bytecode.Entries[observer.root].Flags()&documentNativeTarget != 0 {
			state.native = &nativeEvaluation{target: compiled.target(direction, options), limits: compiled.nativeLimits(ctx, direction)}
		}
		output, err := observer.build(state)
		if err != nil {
			return fail(err)
		}
		if err := checkPlannedOutputLimits(output, inputLimits, "mapping_observe"); err != nil {
			return fail(err)
		}
	}
	if err := options.packageTransaction.resolveDispositions(); err != nil {
		return fail(err)
	}
	return options.packageTransaction.stage(state, false)
}

// --- plan_events.go ---

func decodePlannedEvents(ctx context.Context, compiled *Compiled, direction Direction, input Value, options EvaluationContext) ([]Event, error) {
	tape, arena := borrowVMTape(options.State)
	defer releaseVMTape(tape, arena)
	output, err := evaluateCoreSlots(ctx, compiled, direction, input, options, tape)
	if err != nil {
		return nil, err
	}
	reader := slotCoreReader(output)
	var usageSpans *usageValueSpans
	reader.ownedUsage = &usageSpans
	reader.usageTrace, _ = ctx.Value(materializationTraceKey{}).(*MaterializationTrace)
	reader.usageRegion = EngineRegion{Direction: direction, Stage: "usage-decode-copy"}
	if output.tag() == vmObject {
		events := make([]Event, 1)
		if err := writeEventSlot(tape, output, &events[0], reader); err != nil {
			return nil, err
		}
		return events, nil
	}
	if output.tag() == vmArray {
		group := tape.container(output)
		events := make([]Event, group.count)
		position := group.first
		for index := range events {
			item := tape.item(position)
			if err := writeEventSlot(tape, item.value, &events[index], reader); err != nil {
				return nil, err
			}
			position = item.next
		}
		return events, nil
	}
	return decodeEventOutputs(output.scalarOutput(), reader)
}

func writeEventSlot(tape *vmTape, slot vmVal, target *Event, reader *valueReader) error {
	if err := writeSlotEvent(tape, slot, target, reader); err != nil {
		_, exact := decodeCoreEventOutputWithin(tape.output(slot), reader)
		if exact != nil {
			return exact
		}
		return fmt.Errorf("typed Event slot rejected a valid contract: %w", err)
	}
	return nil
}

func decodeEventOutputs(output JSONOutput, reader *valueReader) ([]Event, error) {
	var items []JSONOutput
	var err error
	switch plannedJSONType(output) {
	case "object":
		items = []JSONOutput{output}
	case "array":
		items, err = coreArrayItems(output)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("expected an array")
	}
	events := make([]Event, len(items))

	for index, item := range items {
		event, err := decodeCoreOutputWithin(item, writeCoreEvent, reader)
		if err != nil {
			return nil, err
		}
		events[index] = *event
	}
	return events, nil
}

// --- plan_field_check.go ---

type ObjectFieldDiagnostic MergeConflictDiagnostic

type compiledObjectFieldCheck struct {
	keys       map[string]bool
	prefixes   []string
	isLeaf     bool
	diagnostic *MergeConflictDiagnostic
}

func compileObjectFieldCheck(expression Expression, path string) (*compiledObjectFieldCheck, error) {
	if expression.Policy != "member" && expression.Policy != "leaf" {
		return nil, fmt.Errorf("%s/policy: expected member or leaf", path)
	}
	if expression.OnUnknown == nil {
		return nil, fmt.Errorf("%s/onUnknown: field rejection diagnostic is required", path)
	}
	classification := MergeConflictDiagnostic(*expression.OnUnknown)
	diagnostic, err := compileMergeConflictDiagnostic(&classification, path+"/onUnknown")
	if err != nil {
		return nil, err
	}
	check := &compiledObjectFieldCheck{keys: make(map[string]bool, len(expression.Keys)), prefixes: slices.Clone(expression.Prefixes), isLeaf: expression.Policy == "leaf", diagnostic: diagnostic}
	for _, key := range expression.Keys {
		if check.keys[key] {
			return nil, fmt.Errorf("%s/keys: duplicate member name", path)
		}
		check.keys[key] = true
	}
	for index, prefix := range check.prefixes {
		if prefix == "" || slices.Contains(check.prefixes[:index], prefix) {
			return nil, fmt.Errorf("%s/prefixes: prefixes must be nonempty and unique", path)
		}
	}
	return check, nil
}

func (check *compiledObjectFieldCheck) allows(key string) bool {
	if check.keys[key] {
		return true
	}
	for _, prefix := range check.prefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func (expression *expressionOperands) validateObjectFields(state *evaluation, output JSONOutput) error {
	fields, err := plannedObjectFields(output)
	if err != nil {
		return err
	}
	check := expression.fieldCheck
	for _, field := range fields {
		if err := check.visit(state, field.key, field.value); err != nil {
			return err
		}
	}
	return nil
}

func (check *compiledObjectFieldCheck) visit(state *evaluation, key string, selected JSONOutput) error {
	if err := state.advance(); err != nil {
		return err
	}
	if check.allows(key) {
		return nil
	}
	path := check.diagnostic.PathPrefix + "/" + escapePointer(key)
	if check.isLeaf {
		var err error
		path, err = firstPlannedObjectLeafPath(state, path, selected)
		if err != nil {
			return err
		}
	}
	return &unknownObjectFieldError{path: path, diagnostic: check.diagnostic}
}

func firstPlannedObjectLeafPath(state *evaluation, path string, value JSONOutput) (string, error) {
	if err := state.ctx.Err(); err != nil {
		return "", err
	}
	for plannedJSONType(value) == "object" {
		fields, err := plannedObjectFields(value)
		if err != nil {
			return "", err
		}
		if len(fields) == 0 {
			break
		}
		path += "/" + escapePointer(fields[0].key)
		value = fields[0].value
	}
	return path, state.ctx.Err()
}

type unknownObjectFieldError struct {
	path       string
	diagnostic *MergeConflictDiagnostic
}

func (failure *unknownObjectFieldError) Error() string {
	return "undeclared object field at " + failure.path
}

func (failure *unknownObjectFieldError) issue(identity Identity, direction Direction) ConversionIssue {
	diagnostic := failure.diagnostic
	return ConversionIssue{Code: diagnostic.Code, Severity: SeverityError, Protocol: identity, Direction: direction,
		Stage: diagnostic.Stage, Path: failure.path, Reason: diagnostic.Reason, Suggestion: diagnostic.Suggestion}
}

// FirstObjectLeafPath follows the lexically first member of each object, stopping
// at an empty object, array or scalar. Values never become diagnostic segments.
func FirstObjectLeafPath(path string, value Value) string {
	for value.IsObject() {
		fields, _ := value.ReadObject()
		if len(fields) == 0 {
			break
		}
		key := sortedKeys(fields)[0]
		path += "/" + escapePointer(key)
		value = fields[key]
	}
	return path
}

// --- plan_index.go ---

type indexEvaluationState struct {
	frames  []*outputIndex
	entries int
	bytes   int
}

type outputIndex struct {
	values map[string]plannedOutput
	policy string
	bytes  int
}

func (expression *expressionOperands) rememberWithOperands(state evaluation, key JSONOutput, value plannedOutput) (plannedOutput, error) {
	if expression.isStreamIndex {
		if err := state.streamTransaction.rememberIndex(state, expression.storageSlot, key, value.output); err != nil {
			return plannedOutput{}, err
		}
		return value, nil
	}
	return expression.rememberLocalValue(state, key, value)
}

func (expression *expressionOperands) rememberLocalValue(state evaluation, keyOutput JSONOutput, value plannedOutput) (plannedOutput, error) {
	key, err := rawIndexKey(keyOutput)
	if err != nil {
		return plannedOutput{}, err
	}
	index := state.indexes.frames[expression.storageSlot]
	previous, exists := index.values[key]
	if exists {
		switch index.policy {
		case "reject":
			return plannedOutput{}, fmt.Errorf("duplicate index key")
		case "first":
			return value, nil
		}
	}
	entries, extraBytes := state.indexes.entries, value.bytes-previous.bytes
	if !exists {
		entries++
		extraBytes += len(key)
	}
	if entries > state.budget.limits.Nodes {
		return plannedOutput{}, resourceFailure("evaluation", "nodes", state.budget.limits.Nodes, entries)
	}
	bytes := state.indexes.bytes + extraBytes
	if bytes > state.budget.limits.BufferBytes {
		return plannedOutput{}, resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, bytes)
	}
	index.values[key] = value
	index.bytes += extraBytes
	state.indexes.entries, state.indexes.bytes = entries, bytes
	return value, nil
}

func (expression *expressionOperands) recallWithKey(state evaluation, keyOutput JSONOutput) (plannedOutput, error) {
	if expression.isStreamIndex {
		value, exists, err := state.streamTransaction.recallIndex(expression.storageSlot, keyOutput)
		if err != nil {
			return plannedOutput{}, err
		}
		if !exists && expression.policy == "reject" {
			return plannedOutput{}, fmt.Errorf("index lookup has no recorded key")
		}
		return plannedOutput{output: value, bytes: normalizedOutputBytes(value)}, nil
	}
	key, err := rawIndexKey(keyOutput)
	if err != nil {
		return plannedOutput{}, err
	}
	index := state.indexes.frames[expression.storageSlot]
	value, exists := index.values[key]
	if !exists && expression.policy == "reject" {
		return plannedOutput{}, fmt.Errorf("index lookup has no recorded key")
	}
	return value, nil
}

func (expression *expressionOperands) forgetWithKey(state evaluation, keyOutput JSONOutput) (plannedOutput, error) {
	key, err := rawIndexKey(keyOutput)
	if err != nil {
		return plannedOutput{}, err
	}
	index := state.indexes.frames[expression.storageSlot]
	value, exists := index.values[key]
	if exists {
		delete(index.values, key)
		bytes := len(key) + value.bytes
		index.bytes -= bytes
		state.indexes.bytes -= bytes
		state.indexes.entries--
	}
	return plannedLeaf(coreBoolean(exists)), nil
}

func rawIndexKey(output JSONOutput) (string, error) {
	if output.node != nil {
		if output.node.wasJSONLeaf {
			value, err := output.Encode(context.Background())
			return value.JSONString(), err
		}
		return "", fmt.Errorf("raw_json index key requires existing JSON; constructed containers are not encoded")
	}
	// Missing is the empty key, distinct from JSON null. Keep escape and number
	// spelling exactly as read, before any enclosing constructor normalizes it.
	return output.value.JSONString(), nil
}

// --- plan_input.go ---

func (state *evaluation) hasOutputReader(from string) bool {
	switch from {
	case "input":
		return !state.scopedInput.IsZero() || state.inputReader != nil || state.coreInput != nil || state.control != nil && state.coreDocument != nil
	case "root":
		return state.rootReader != nil || state.control != nil && state.coreDocument != nil
	case "item":
		return state.itemOutput != nil
	case "binding", "state":
		return true
	}
	return false
}

func (state *evaluation) hasBorrowedOutputReader(from string) bool {
	return state.hasOutputReader(from)
}

// Core readers select only the requested field. Container values stay as output
// plans until a scalar operation or the final wire actually needs JSON bytes.
func (expression *expressionOperands) readOutput(state *evaluation) (JSONOutput, bool, error) {
	var output JSONOutput
	var err error
	switch {
	case state.coreRequest != nil && expression.requestField != 0:
		output, err = readCoreRequestField(state.coreRequest, expression.requestField, expression.pointer[1:], state.cache)

	case expression.from == "input" && !state.scopedInput.IsZero():
		output, err = readExpressionOutputPointer(state.scopedInput, expression.pointer, state.valueReader, state.objectReader)
	case expression.from == "input" && state.inputReader != nil:
		output, err = state.inputReader(expression.pointer)
	case expression.from == "input" && state.coreInput != nil:
		output, err = readControlDocument(state.coreInput, expression.pointer, state.cache)
	case expression.from == "root" && state.rootReader != nil:
		output, err = state.rootReader(expression.pointer)
	case state.control != nil && state.coreDocument != nil && (expression.from == "input" || expression.from == "root"):
		output, err = readControlDocument(state.coreDocument, expression.pointer, state.cache)
	case expression.from == "item" && state.itemOutput != nil:
		output, err = readExpressionOutputPointer(*state.itemOutput, expression.pointer, state.valueReader, state.objectReader)
	case expression.from == "binding":
		output, err = readExpressionOutputPointer(state.bindings[expression.storageSlot], expression.pointer, state.valueReader, state.objectReader)
	case expression.from == "state":
		selected := JSONLeaf(state.streamSlots[expression.storageSlot])
		if slots := state.streamTransaction.slotRegions(); expression.storageSlot < len(slots) && !slots[expression.storageSlot].IsZero() {
			selected = slots[expression.storageSlot]
		}
		output, err = readOutputPointerWithObjectReader(selected, expression.pointer, state.valueReader, state.objectReader)
	default:
		return JSONOutput{}, false, nil
	}
	if err != nil {
		return JSONOutput{}, true, fmt.Errorf("%s: %w", expression.diagnosticPath(), err)
	}
	if expression.isRequired && output.IsZero() {
		return JSONOutput{}, true, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
	}
	return output, true, nil
}

func readExpressionOutputPointer(output JSONOutput, pointer []string, reader *valueReader, objects *planObjectReader) (JSONOutput, error) {
	return readOutputPointerWithObjectReader(output, pointer, reader, objects)
}

func (expression *expressionOperands) buildReadOutput(state *evaluation) (value plannedOutput, err error) {
	defer func() {
		if err != nil {
			err = locateMappingError(expression.diagnosticPath(), err)
		}
	}()
	if err := state.advance(); err != nil {
		return plannedOutput{}, err
	}
	output, _, err := expression.readOutput(state)
	if err != nil || output.IsZero() {
		return plannedOutput{}, err
	}
	return plannedOutput{output, normalizedOutputBytes(output)}, nil
}

func (expression *expressionOperands) readRequestObject(state evaluation) (object Object, isPresent bool, err error) {
	defer func() {
		if err != nil {
			err = locateMappingError(expression.diagnosticPath(), err)
		}
	}()
	if err := state.advance(); err != nil {
		return nil, false, err
	}
	object, isPresent, err = selectCoreRequestPointerObject(state.coreRequest, expression.pointer)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", expression.diagnosticPath(), err)
	}
	if expression.isRequired && !isPresent {
		return nil, false, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
	}
	// coreRequest is bound only after the whole input fits this evaluation's
	// budget. Shape queries do not need a normalized copy of every member value.
	return object, isPresent, nil
}

func readOutputPointer(output JSONOutput, pointer []string, reader *valueReader) (JSONOutput, error) {
	return readOutputPointerWithObjectReader(output, pointer, reader, nil)
}

func readOutputPointerWithObjectReader(output JSONOutput, pointer []string, reader *valueReader, objects *planObjectReader) (JSONOutput, error) {
	for index, key := range pointer {
		if output.node == nil {
			value, err := readValuePointerWithObjectReader(output.value, pointer[index:], reader.forParent(output.value), objects)
			child := JSONLeaf(value).withRawOrigin(output.rawOrigin)
			child.embeddedRoot = output.embeddedRoot && !child.IsZero()
			return child, err
		}
		if output.node.object {
			var selected JSONOutput
			for index := range output.node.fieldCount() {
				field := output.node.fieldAt(index)
				name := field.key
				if !output.node.hasCanonicalKeys {
					name = coreJSONKey(name)
				}
				if name == key {
					selected = field.value
				}
			}
			output = selected
			continue
		}
		item, err := strconv.Atoi(key)
		if err != nil || item < 0 || strconv.Itoa(item) != key {
			return JSONOutput{}, fmt.Errorf("invalid array index in JSON pointer")
		}
		if item >= output.node.itemCount() {
			return JSONOutput{}, nil
		}
		output = output.node.itemAt(item)
	}
	return output, nil
}

// --- plan_json_digest.go ---

func digestPlannedDocumentValue(state evaluation, input plannedOutput) (plannedOutput, error) {
	if input.output.IsZero() {
		return input, nil
	}
	hasher := streamValueHasher{ctx: state.ctx, digest: sha256.New()}
	digest, err := hasher.sum(input.output)
	if err != nil {
		return plannedOutput{}, err
	}
	return plannedLeaf(StringValue(hex.EncodeToString(digest[:]))), nil
}

// --- plan_keys.go ---

func buildDocumentKeyArray(state evaluation, keys []string) (plannedOutput, error) {
	bytes := 2
	for index, key := range keys {
		if index != 0 {
			bytes++
		}
		bytes += jsonStringBytes(key)
		if bytes > state.budget.limits.BufferBytes {
			return plannedOutput{}, resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, bytes)
		}
	}
	// Measure escaping before allocating encoded keys: a large HTML key can
	// otherwise expand beyond the budget even when its source object fits.
	items := make([]JSONOutput, len(keys))
	for index, key := range keys {
		items[index] = JSONLeaf(StringValue(key))
	}
	return plannedOutput{output: JSONOutput{node: &jsonOutputNode{items: items}}, bytes: bytes}, nil
}

func outputObjectKeys(output JSONOutput) ([]string, error) {
	var keys []string
	if output.node != nil {
		if !output.node.object {
			return nil, fmt.Errorf("expected JSON object")
		}
		keys = make([]string, 0, len(output.node.directFields()))
		for _, field := range output.node.directFields() {
			keys = append(keys, coreJSONKey(field.key))
		}
	} else {
		if !output.value.IsObject() {
			return nil, fmt.Errorf("expected JSON object")
		}
		node := ast.NewRaw(output.value.raw)
		properties, err := node.Properties()
		if err != nil {
			return nil, err
		}
		var pair ast.Pair
		for properties.Next(&pair) {
			keys = append(keys, coreJSONKey(pair.Key))
		}
		if err := node.Check(); err != nil {
			return nil, err
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys), nil
}

// --- plan_links.go ---

type linkRecord struct {
	kind, key, group, path string
}

type linkDefinition struct {
	group, path string
	isConsumed  bool
}

func (expression *expressionOperands) checkPlannedLinks(state evaluation, input plannedOutput) (plannedOutput, error) {
	records, err := newScalarArrayReader(input.output)
	if err != nil {
		return plannedOutput{}, err
	}
	byKey := make(map[string]*linkDefinition)
	byGroup := make(map[string]map[*linkDefinition]struct{})
	var definitions []*linkDefinition
	retainedBytes, pendingCount := 0, 0
	for value, more := records.next(); more; value, more = records.next() {
		if err := state.advance(); err != nil {
			return plannedOutput{}, err
		}
		record, err := readLinkRecord(value, expression.policy)
		if err != nil {
			return plannedOutput{}, err
		}
		if record.kind == "barrier" {
			if pendingCount != 0 {
				return plannedOutput{}, linkFailure(record.path, "pending links must resolve before this boundary", nil)
			}
			continue
		}
		if record.kind == "define" {
			if record.key != "" && byKey[record.key] != nil {
				return plannedOutput{}, linkFailure(record.path, "link identity is already defined", nil)
			}
			limits := state.budget.limits
			if len(definitions) >= limits.StateItems {
				return plannedOutput{}, resourceFailure("links", "items", limits.StateItems, len(definitions)+1)
			}
			retainedBytes += len(record.key) + len(record.group) + len(record.path)
			if retainedBytes > limits.BufferBytes {
				return plannedOutput{}, resourceFailure("links", "bytes", limits.BufferBytes, retainedBytes)
			}
			definition := &linkDefinition{group: record.group, path: record.path}
			definitions = append(definitions, definition)
			pendingCount++
			if record.key != "" {
				byKey[record.key] = definition
			}
			if record.group != "" {
				if byGroup[record.group] == nil {
					byGroup[record.group] = make(map[*linkDefinition]struct{})
				}
				byGroup[record.group][definition] = struct{}{}
			}
			continue
		}
		definition := byKey[record.key]
		if record.key == "" {
			pending := byGroup[record.group]
			if len(pending) != 1 {
				return plannedOutput{}, linkFailure(record.path, "link group must identify exactly one pending definition", nil)
			}
			for entry := range pending {
				definition = entry
			}
		}
		if definition == nil {
			return plannedOutput{}, linkFailure(record.path, "link has no preceding definition", nil)
		}
		if definition.isConsumed {
			return plannedOutput{}, linkFailure(record.path, "link definition is already consumed", nil)
		}
		definition.isConsumed = true
		pendingCount--
		if definition.group != "" {
			delete(byGroup[definition.group], definition)
		}
	}
	if expression.isRequired && pendingCount != 0 {
		for _, definition := range definitions {
			if err := state.advance(); err != nil {
				return plannedOutput{}, err
			}
			if !definition.isConsumed {
				return plannedOutput{}, linkFailure(definition.path, "link definition has no result", nil)
			}
		}
	}
	return plannedLeaf(coreBoolean(true)), nil
}

func readLinkRecord(value JSONOutput, policy string) (linkRecord, error) {
	fields, err := plannedObjectFields(value)
	if err != nil {
		return linkRecord{}, linkFailure("", "link record requires an object", err)
	}
	var kind, key, group, path JSONOutput
	for _, field := range fields {
		switch field.key {
		case "kind":
			kind = field.value
		case "key":
			key = field.value
		case "group":
			group = field.value
		case "path":
			path = field.value
		}
	}
	record := linkRecord{}
	record.path, err = readPlannedString(path)
	if err != nil {
		return record, linkFailure("", "link record requires its wire pointer", err)
	}
	if _, err := parsePointer(record.path); err != nil {
		return record, linkFailure("", "link record requires a valid wire pointer", err)
	}
	record.kind, err = readPlannedString(kind)
	if err != nil || record.kind != "define" && record.kind != "resolve" && record.kind != "barrier" {
		return record, linkFailure(record.path, "link action must be define, resolve or barrier", err)
	}
	if record.kind == "barrier" {
		return record, nil
	}
	for _, field := range []struct {
		name   string
		value  JSONOutput
		target *string
	}{{"key", key, &record.key}, {"group", group, &record.group}} {
		if field.value.IsZero() {
			continue
		}
		*field.target, err = readPlannedString(field.value)
		if err != nil || *field.target == "" {
			return record, linkFailure(record.path, fmt.Sprintf("link %s must be a nonempty string", field.name), err)
		}
	}
	if record.key == "" && (policy == "key" || record.group == "") {
		return record, linkFailure(record.path, "link requires a key or an explicitly enabled group", nil)
	}
	return record, nil
}

func linkFailure(path, reason string, cause error) error {
	return &declaredCheckError{err: &ConversionError{Cause: cause, Issues: []ConversionIssue{{
		Code: InvalidAssociation, Severity: SeverityError, Stage: "wire", Path: path, Reason: reason,
	}}}}
}

// --- plan_merge_deep.go ---

type ObjectMergeConflictError struct {
	Path string
}

func (failure *ObjectMergeConflictError) Error() string {
	return fmt.Sprintf("deep object merge conflicts at %s", failure.Path)
}

type deepObjectMerge struct {
	state   evaluation
	members int
}

func (expression *expressionOperands) mergeDeepOperands(state evaluation, operands []plannedOutput) (map[string]JSONOutput, error) {
	merge := deepObjectMerge{state: state}
	fields, err := merge.fields(operands, "", 1)
	if err != nil {
		return nil, expression.deepConflict(err)
	}
	return fields, nil
}

func (expression *expressionOperands) deepConflict(err error) error {
	if conflict, ok := err.(*ObjectMergeConflictError); ok && expression.onConflict != nil {
		return &mergeConflictDiagnosticError{diagnostic: expression.onConflict, conflict: conflict}
	}
	return err
}

func (merge *deepObjectMerge) enter(depth int) error {
	if err := merge.state.ctx.Err(); err != nil {
		return err
	}
	if depth > merge.state.budget.limits.Depth {
		return resourceFailure("evaluation", "depth", merge.state.budget.limits.Depth, depth)
	}
	return nil
}

func (merge *deepObjectMerge) visitMember() error {
	merge.members++
	if merge.members > merge.state.budget.limits.Nodes {
		return resourceFailure("evaluation", "nodes", merge.state.budget.limits.Nodes, merge.members)
	}
	return merge.state.advance()
}

func (merge *deepObjectMerge) fields(operands []plannedOutput, path string, depth int) (map[string]JSONOutput, error) {
	if err := merge.enter(depth); err != nil {
		return nil, err
	}
	fields := make(map[string]JSONOutput)
	for _, operand := range operands {
		selected, err := plannedObjectFields(operand.output)
		if err != nil {
			return nil, err
		}
		for _, field := range selected {
			if err := merge.visitMember(); err != nil {
				return nil, err
			}
			value := field.value
			if previous, exists := fields[field.key]; exists {
				childPath := path + "/" + escapePointer(field.key)
				if plannedJSONType(previous) != "object" || plannedJSONType(value) != "object" {
					return nil, &ObjectMergeConflictError{Path: childPath}
				}
				pair := [2]plannedOutput{{output: previous}, {output: value}}
				child, err := merge.fields(pair[:], childPath, depth+1)
				if err != nil {
					return nil, err
				}
				value = JSONObject(child)
			}
			fields[field.key] = value
		}
	}
	// New containers carry no origin tag. Unchanged children remain immutable
	// references; only overlapping object pairs acquire replacement containers.
	return fields, nil
}

// --- plan_native_capture.go ---

type nativeLocation struct {
	path   string
	isWire bool
}

// Capture state exists only for wire programs which request Native or provenance.
// Locations follow raw reads, bindings and source-array iterations. Constructed
// or reordered containers have no location; equal contents cannot prove origin.
type nativeCaptureState struct {
	source           Provenance
	item             nativeLocation
	input            nativeLocation
	hasInputScope    bool
	bindings         []nativeLocation
	isNativeDisabled bool
}

func (compiled *Compiled) newNativeCapture(direction Direction, options EvaluationContext) *nativeCaptureState {
	mapping := compiled.mappings[direction]
	if !mapping.hasSourceCapture && (!compiled.native.Preserve || !mapping.hasNativeCapture) {
		return nil
	}
	return &nativeCaptureState{source: Provenance{Protocol: compiled.identity, Direction: direction, Scope: options.Scope}, isNativeDisabled: !compiled.native.Preserve}
}

func (expression *expressionOperands) nativeReadLocation(capture *nativeCaptureState) nativeLocation {
	if expression.op != "read" {
		return nativeLocation{}
	}
	location := nativeLocation{isWire: true}
	switch expression.from {
	case "input":
		if capture.hasInputScope {
			location = capture.input
		}
	case "root":
	case "item":
		location = capture.item
	case "binding":
		location = capture.bindings[expression.storageSlot]
	default:
		return nativeLocation{}
	}
	if location.isWire {
		for _, key := range expression.pointer {
			location.path += "/" + escapePointer(key)
		}
	}
	return location
}

func (capture *nativeCaptureState) forOperandItem(source *expressionOperands, index int) *nativeCaptureState {
	child := *capture
	child.item = source.nativeReadLocation(capture)
	if child.item.isWire {
		child.item.path += "/" + strconv.Itoa(index)
	}
	return &child
}

func captureExpressionWire(operation string, operand *expressionOperands, state evaluation, selected plannedOutput) (plannedOutput, error) {
	source, err := captureSelectedLocation(operand, state, selected.output)
	if err != nil {
		return plannedOutput{}, err
	}
	if operation == "capture_source" {
		return plannedOutput{output: source, bytes: normalizedOutputBytes(source)}, nil
	}
	selected = selected.normalizeForContainer(state.cache)
	output := JSONObject(map[string]JSONOutput{"source": source, "value": selected.output})
	output.node.origin = capturedNativeOrigin
	return plannedOutput{output: output, bytes: normalizedOutputBytes(output)}, nil
}

func captureSelectedLocation(operand *expressionOperands, state evaluation, selected JSONOutput) (JSONOutput, error) {
	location := operand.nativeReadLocation(state.capture)
	if !location.isWire || selected.node != nil || selected.IsZero() {
		return JSONOutput{}, fmt.Errorf("native capture requires a present value at a proven original wire location")
	}
	origin := state.capture.source
	origin.Path = location.path
	source, err := readCoreProvenance(origin, nil, nil)
	if err != nil {
		return JSONOutput{}, err
	}
	source.node.origin = capturedProvenanceOrigin
	return source, nil
}

// --- plan_native_replay.go ---

type nativeEvaluation struct {
	target       Target
	limits       Limits
	continuation *continuationInput
}

type nativeLocationPattern struct {
	prefix, suffix string
}

func (compiled *Compiled) newNativeEvaluation(ctx context.Context, direction Direction, options EvaluationContext) *nativeEvaluation {
	if !compiled.mappings[direction].hasNativeTarget {
		return nil
	}
	return &nativeEvaluation{
		target:       Target{Protocol: compiled.identity, Direction: direction, Scope: options.Scope},
		limits:       compiled.nativeLimits(ctx, direction),
		continuation: options.continuationInput,
	}
}

func (expression *expressionOperands) selectNativeTarget(state evaluation, source plannedOutput) (plannedOutput, error) {
	if expression.op == "native_matches" {
		return expression.matchNativeLocation(source.output, state.native.target)
	}
	if source.output.IsZero() || coreOutputIsNull(source.output) {
		return plannedOutput{}, IssuesError([]ConversionIssue{{
			Code: UnsupportedCapability, Severity: SeverityError, Stage: "wire", Path: "/native",
			Reason:     "native node has no equivalent in the target protocol",
			Suggestion: "Use a target with an equivalent declared mapping; preserve the original capability.",
		}})
	}
	native, err := decodeCoreOutput(source.output, writeCoreNative)
	if err != nil {
		return plannedOutput{}, err
	}
	// Authorize the snapshot observed by the mapping. Typed core reads retain
	// their existing JSON normalization; replay never bypasses that boundary.
	value, err := ReplayNative(*native, state.native.target, nil, state.native.limits)
	if err == nil && state.native.continuation != nil && state.native.continuation.containsRemoval(native.Source.Path) {
		selection := state.native.continuation
		if selection.removals[native.Source.Path] {
			return plannedOutput{}, operationMetadataError("/continuation", "consumed carrier cannot be replayed as provider content")
		}
		if native.Source.Protocol != selection.compiled.identity {
			return plannedOutput{}, operationMetadataError("/continuation", "native carrier source revision changed")
		}
		original, readErr := readValuePointer(selection.input, mustContinuationPointer(native.Source.Path))
		if readErr != nil || !equalValues(original, native.Value) {
			return plannedOutput{}, operationMetadataError("/continuation", "native carrier fragment no longer matches its source")
		}
		value, err = selection.strip(state.ctx, value, native.Source.Path, state.native.limits)
	}
	return plannedLeaf(value), err
}

func (expression *expressionOperands) matchNativeLocation(output JSONOutput, target Target) (plannedOutput, error) {
	if output.IsZero() || coreOutputIsNull(output) {
		return plannedLeaf(coreBoolean(false)), nil
	}
	origin, err := decodeCoreOutput(output, writeCoreProvenance)
	if err != nil {
		return plannedOutput{}, err
	}
	if !CanPreserveNative(*origin, target) {
		return plannedLeaf(coreBoolean(false)), nil
	}
	location := expression.nativeLocation
	index, hasParent := strings.CutPrefix(origin.Path, location.prefix)
	index, hasField := strings.CutSuffix(index, location.suffix)
	if !hasParent || !hasField {
		return plannedLeaf(coreBoolean(false)), nil
	}
	position, err := strconv.Atoi(index)
	return plannedLeaf(coreBoolean(err == nil && position >= 0)), nil
}

// --- plan_numeric.go ---

const (
	jsonIntegerBase      = 10
	jsonIntegerBits      = 64
	maxIntegerParseBytes = 18
)

// Values are already valid JSON. The leading token identifies their kind;
// inspecting a numeric type must not expand an exponent or decode a payload.
func plannedJSONType(output JSONOutput) string {
	if output.node != nil {
		if output.node.object {
			return "object"
		}
		return "array"
	}
	return jsonValueKind(output.value)
}

func readPlannedInteger(output JSONOutput) (int64, error) {
	if plannedJSONType(output) != "number" {
		return 0, fmt.Errorf("expected an int64 number")
	}
	value, err := decodeInteger(output.value)
	if err != nil {
		return 0, fmt.Errorf("expected an int64 number: %w", err)
	}
	return value, nil
}

// Callers establish a valid numeric Value. Keep the codec's acceptance and
// error contract for decimal, exponent and out-of-range spellings.
func decodeInteger(value Value) (int64, error) {
	raw := strings.TrimSpace(value.raw)
	if len(raw) <= maxIntegerParseBytes && !strings.ContainsAny(raw, ".eE") {
		number, _ := strconv.ParseInt(raw, jsonIntegerBase, jsonIntegerBits)
		return number, nil
	}
	var number int64
	err := value.Decode(&number)
	return number, err
}

func (expression *expressionOperands) integerFromOperands(operands []plannedOutput, operandPath func(int) string) (plannedOutput, error) {
	var integers [operandWorkspaceCapacity]int64
	values := selectOperandStorage(integers[:], len(operands))
	for index, operand := range operands {
		var err error
		values[index], err = readPlannedInteger(operand.output)
		if err != nil {
			return plannedOutput{}, locateMappingError(operandPath(index), err)
		}
	}
	left, right := values[0], values[1]
	switch expression.operation {
	case "lt":
		return plannedLeaf(coreBoolean(left < right)), nil
	case "lte":
		return plannedLeaf(coreBoolean(left <= right)), nil
	case "gt":
		return plannedLeaf(coreBoolean(left > right)), nil
	case "gte":
		return plannedLeaf(coreBoolean(left >= right)), nil
	case "subtract":
		if right > 0 && left < math.MinInt64+right || right < 0 && left > math.MaxInt64+right {
			return plannedOutput{}, fmt.Errorf("int64 subtraction overflow")
		}
		return plannedLeaf(coreInteger(left - right)), nil
	case "multiply":
		product := left * right
		if left != 0 && product/left != right || left == -1 && right == math.MinInt64 {
			return plannedOutput{}, fmt.Errorf("int64 multiplication overflow")
		}
		return plannedLeaf(coreInteger(product)), nil
	case "divide", "remainder":
		if right == 0 {
			return plannedOutput{}, fmt.Errorf("int64 division by zero")
		}
		if expression.operation == "remainder" {
			return plannedLeaf(coreInteger(left % right)), nil
		}
		if left == math.MinInt64 && right == -1 {
			return plannedOutput{}, fmt.Errorf("int64 division overflow")
		}
		return plannedLeaf(coreInteger(left / right)), nil
	case "add":
		total := left
		for _, next := range values[1:] {
			if next > 0 && total > math.MaxInt64-next || next < 0 && total < math.MinInt64-next {
				return plannedOutput{}, fmt.Errorf("int64 addition overflow")
			}
			total += next
		}
		return plannedLeaf(coreInteger(total)), nil
	}
	panic("uncompiled integer operation")
}

// The caller has established valid numeric JSON. Compare decimal positions so
// even enormous exponents need neither expanded digits nor floating point.
func isIntegralNumber(raw string) bool {
	raw = strings.TrimSpace(raw)
	mantissa, exponent := raw, 0
	if position := strings.IndexAny(raw, "eE"); position >= 0 {
		mantissa = raw[:position]
		exponent = readBoundedExponent(raw[position+1:], len(mantissa))
	}
	fractionalDigits := 0
	if position := strings.IndexByte(mantissa, '.'); position >= 0 {
		fractionalDigits = len(mantissa) - position - 1
	}
	trailingZeros := 0
	for position := len(mantissa) - 1; position >= 0; position-- {
		digit := mantissa[position]
		if digit == '.' || digit == '-' {
			continue
		}
		if digit != '0' {
			return exponent >= fractionalDigits-trailingZeros
		}
		trailingZeros++
	}
	return true
}

// Only the exponent's relation to mantissa length matters for integrality.
func readBoundedExponent(raw string, limit int) int {
	isNegative := raw[0] == '-'
	if isNegative || raw[0] == '+' {
		raw = raw[1:]
	}
	exponent := 0
	for position := range len(raw) {
		digit := int(raw[position] - '0')
		if exponent > limit/jsonIntegerBase || exponent == limit/jsonIntegerBase && digit > limit%jsonIntegerBase {
			exponent = limit
			break
		}
		exponent = exponent*jsonIntegerBase + digit
	}
	if isNegative {
		return -exponent
	}
	return exponent
}

// --- plan_object_entries.go ---

func buildEntriesFromFields(state evaluation, path string, fields []jsonOutputField) (plannedOutput, error) {
	node := &jsonOutputNode{}
	reservePlannedItems(node, len(fields))
	bytes := 2
	for _, field := range fields {
		if err := state.advance(); err != nil {
			return plannedOutput{}, err
		}
		entry := JSONOutput{node: &jsonOutputNode{object: true}}
		entry.node.appendDirectField(jsonOutputField{key: "key", value: JSONLeaf(StringValue(field.key))})
		entry.node.appendDirectField(jsonOutputField{key: "value", value: field.value})
		bytes += appendPlannedItem(node, plannedOutput{output: entry, bytes: normalizedOutputBytes(entry)}, state.cache)
		if err := state.checkWorkBuffer(path, bytes); err != nil {
			return plannedOutput{}, err
		}
	}
	return plannedOutput{output: JSONOutput{node: node}, bytes: bytes}, nil
}

func (expression *expressionOperands) entryFieldsFromOutput(output JSONOutput) ([]jsonOutputField, error) {
	if expression.policy == "preserve" {
		return coreObjectFields(output)
	}
	return plannedObjectFields(output)
}

func (expression *expressionOperands) entryOperandsToFields(state evaluation, output JSONOutput) (map[string]JSONOutput, error) {
	items, err := newScalarArrayReader(output)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]JSONOutput)
	for item, more := items.next(); more; item, more = items.next() {
		if err := state.advance(); err != nil {
			return nil, err
		}
		members, err := plannedObjectFields(item)
		if err != nil {
			return nil, err
		}
		if len(members) != 2 || members[0].key != "key" || members[1].key != "value" {
			return nil, fmt.Errorf("object entry requires exactly key and value")
		}
		key, err := readPlannedString(members[0].value)
		if err != nil {
			return nil, err
		}
		if err := expression.insertObjectEntry(&state, fields, key, members[1].value); err != nil {
			return nil, err
		}
	}
	return fields, nil
}

func (expression *expressionOperands) insertObjectEntry(state *evaluation, fields map[string]JSONOutput, key string, value JSONOutput) error {
	if previous, exists := fields[key]; exists && expression.policy != "last" {
		if expression.policy == "first" {
			return nil
		}
		if expression.policy == "identical" {
			isEqual, err := equalEmbeddedDocumentBytes(state.ctx, previous, value)
			if err != nil || isEqual {
				return err
			}
		}
		conflict := &ObjectMergeConflictError{Path: "/" + escapePointer(key)}
		if diagnostic := expression.onConflict; diagnostic != nil {
			return &mergeConflictDiagnosticError{diagnostic: diagnostic, conflict: conflict}
		}
		return conflict
	}
	fields[key] = value
	return nil
}

func addReboundEntryBytes(bytes int, key string, valueBytes int) int {
	if bytes != 2 {
		bytes++
	}
	return bytes + len(`{"key":,"value":}`) + jsonStringBytes(key) + valueBytes
}

// --- plan_object_reader.go ---

const (
	objectReuseReads            = 2
	objectReaderChildren        = 8
	objectReaderInitialChildren = 2
)

// Each reader lives within its input or iteration item's existing lifetime.
// Parent readers describe enclosing active scopes, never previously visited items.
type planObjectReader struct {
	root     immutableSpan
	fields   *objectFieldView
	parent   *planObjectReader
	children []objectReadView
}

type objectReadView struct {
	identity immutableSpan
	fields   *objectFieldView
}

func newPlanObjectReader(input Value, readCount int) *planObjectReader {
	if readCount < objectReuseReads || !input.IsObject() {
		return nil
	}
	return &planObjectReader{root: spanIdentity(input.raw)}
}

func (reader *planObjectReader) ownerFor(value Value) *planObjectReader {
	identity := spanIdentity(value.raw)
	for ; reader != nil; reader = reader.parent {
		if reader.root == identity {
			return reader
		}
	}
	return nil
}

// Entering a nested scope may reuse a table already held by an active owner.
// The child owns only its reader; the shared field table stays immutable.
func (reader *planObjectReader) fieldsFor(value Value) *objectFieldView {
	identity := spanIdentity(value.raw)
	for ; reader != nil; reader = reader.parent {
		if reader.root == identity {
			return reader.fields
		}
		for _, child := range reader.children {
			if child.identity == identity {
				return child.fields
			}
		}
	}
	return nil
}

func (reader *planObjectReader) readOwnedMemberObserved(value Value, key string, owner *valueReader) (Value, error) {
	if reader == nil {
		return scanObjectMemberObserved(value, key, owner)
	}
	borrowed := valueReader{isBorrowed: true}
	if owner != nil {
		borrowed.trace, borrowed.region = owner.trace, owner.region
		borrowed.index = owner.index
	}
	fields, err := reader.readFields(value, &borrowed)
	if err != nil {
		return Value{}, err
	}
	selected, _ := fields.readMember(key)
	return selected, nil
}

// Only the current root and its bounded descendants share a field table. Values
// and plain keys borrow immutable input; consumers must not mutate these views.
func (reader *planObjectReader) readFields(value Value, borrowed *valueReader) (*objectFieldView, error) {
	if reader == nil {
		return value.readObjectView(borrowed)
	}
	identity := spanIdentity(value.raw)
	if reader.root == identity {
		if reader.fields == nil {
			fields, err := value.readObjectView(borrowed)
			reader.fields = fields
			return fields, err
		}
		return reader.fields, nil
	}
	for _, child := range reader.children {
		if child.identity == identity {
			return child.fields, nil
		}
	}
	fields, err := value.readObjectView(borrowed)
	if err != nil {
		return nil, err
	}
	reader.cacheChild(objectReadView{identity: identity, fields: fields})
	return fields, nil
}

func (reader *planObjectReader) cacheChild(child objectReadView) {
	if len(reader.children) >= objectReaderChildren {
		return
	}
	if len(reader.children) == cap(reader.children) {
		capacity := objectReaderChildren
		if len(reader.children) == 0 {
			capacity = objectReaderInitialChildren
		}
		children := make([]objectReadView, len(reader.children), capacity)
		copy(children, reader.children)
		reader.children = children
	}
	reader.children = append(reader.children, child)
}

func (reader *planObjectReader) releaseItem(_ error) {
	if reader == nil {
		return
	}
	*reader = planObjectReader{}
}

// --- plan_output.go ---

type compiledOutputPlan struct {
	opcode                 documentOpcode
	hasCanonicalFields     bool
	hasStreamWrites        bool
	borrowsScalarInput     bool
	hasRecursion           bool
	expression             *compiledExpression
	collections            *outputPlanCollections
	items                  []*compiledOutputPlan
	source                 *compiledOutputPlan
	body                   *compiledOutputPlan
	when                   *compiledOutputPlan
	then                   *compiledOutputPlan
	otherwise              *compiledOutputPlan
	bindingSlots           int
	indexSlots             int
	rootObjectReads        uint8
	itemObjectReads        uint8
	hasCapture             bool
	hasSourceCapture       bool
	hasNativeTarget        bool
	hasOutputStreamRead    bool
	hasEncodingStateRead   bool
	hasRequestObjectSource bool
}

type outputPlanCollections struct {
	fields []outputPlanField
	cases  map[string]*compiledOutputPlan
}

type outputPlanField struct {
	key        string
	keyBytes   int
	expression *compiledOutputPlan
}

func (plan *compiledOutputPlan) isInputIdentity() bool {
	return plan != nil && plan.expression.isInputIdentity()
}

func newOutputPlan(expression *compiledExpression) *compiledOutputPlan {
	if expression.op != "object" && expression.op != "choose" {
		return &compiledOutputPlan{expression: expression}
	}
	storage := &struct {
		compiledOutputPlan
		collections outputPlanCollections
	}{}
	storage.expression = expression
	storage.compiledOutputPlan.collections = &storage.collections
	return &storage.compiledOutputPlan
}

func (plan *compiledOutputPlan) readCollections() ([]outputPlanField, map[string]*compiledOutputPlan) {
	if plan.collections == nil {
		return nil, nil
	}
	return plan.collections.fields, plan.collections.cases
}

func bindsIterationItem(operation string) bool {
	switch operation {
	case "map", "flatmap", "walk", "visit":
		return true
	default:
		return false
	}
}

func compileOutputPlan(expression *compiledExpression) (*compiledOutputPlan, bool) {
	if expression == nil {
		return nil, true
	}
	if expression.outputPlan != nil {
		return expression.outputPlan, true
	}
	plan := newOutputPlan(expression)
	plan.opcode = documentOpcodeFor(expression.op)
	if !plan.isExecutable() {
		return nil, false
	}
	if expression.op == "let" || expression.op == "read" && expression.from == "binding" {
		plan.bindingSlots = expression.storageSlot + 1
	}
	if !expression.isStreamIndex && (expression.op == "with_index" || expression.op == "remember" || expression.op == "recall" || expression.op == "forget" || expression.op == "index_size") {
		plan.indexSlots = expression.storageSlot + 1
	}
	if expression.op == "read" && len(expression.pointer) != 0 {
		switch expression.from {
		case "input", "root":
			plan.rootObjectReads = 1
		case "item":
			plan.itemObjectReads = 1
		}
	}
	plan.hasStreamWrites = expression.op == "require_disposition" || expression.op == "resolve_item" || expression.op == "track_text" || expression.op == "track_array" || expression.op == "track_position" || expression.op == "track_tool" || expression.op == "buffer_text" || expression.op == "buffer_array" || expression.op == "resume_text" || expression.op == "resume_tool" || expression.op == "remember" && expression.isStreamIndex
	plan.hasCapture = expression.op == "capture_native"
	plan.hasSourceCapture = expression.op == "capture_source" || expression.op == "is_carrier"
	plan.hasRecursion = expression.op == "recur"
	plan.hasNativeTarget = expression.op == "replay_native" || expression.op == "native_matches"
	plan.hasOutputStreamRead = expression.op == "read" && expression.from == "runtime" && len(expression.pointer) == 2 && (expression.pointer[0] == "stream" || expression.pointer[0] == "emission")
	plan.hasEncodingStateRead = expression.op == "read" && expression.from == "runtime" && len(expression.pointer) == 2 && expression.pointer[0] == "encoding"
	if (expression.op == "keys" || expression.op == "type") && expression.source != nil && expression.source.op == "read" && (expression.source.from == "input" || expression.source.from == "root") {
		plan.hasRequestObjectSource = isCoreRequestPointerObjectPath(expression.source.pointer)
	}
	// Nested iteration bodies bind a different item; their reads cannot justify
	// retaining the caller's item parse tree.
	for _, child := range []struct {
		source      *compiledExpression
		target      **compiledOutputPlan
		hasSameItem bool
	}{
		{expression.source, &plan.source, true},
		{expression.body, &plan.body, !bindsIterationItem(expression.op)},
		{expression.when, &plan.when, expression.op != "filter" && expression.op != "group_runs"},
		{expression.then, &plan.then, true},
		{expression.otherwise, &plan.otherwise, true},
	} {
		compiled, ok := compileOutputPlan(child.source)
		if !ok {
			return nil, false
		}
		*child.target = compiled
		plan.mergeRequirements(compiled, child.hasSameItem)
	}
	if expression.op == "object" {
		plan.hasCanonicalFields = true
		for _, key := range expression.fieldKeys {
			plan.hasCanonicalFields = plan.hasCanonicalFields && utf8.ValidString(key)
			child, ok := compileOutputPlan(expression.fields[key])
			if !ok {
				return nil, false
			}
			plan.collections.fields = append(plan.collections.fields, outputPlanField{key, jsonStringBytes(key), child})
			plan.mergeRequirements(child, true)
		}
	}
	for _, item := range expression.items {
		child, ok := compileOutputPlan(item)
		if !ok {
			return nil, false
		}
		plan.items = append(plan.items, child)
		plan.mergeRequirements(child, true)
	}
	if len(expression.cases) != 0 {
		plan.collections.cases = make(map[string]*compiledOutputPlan, len(expression.cases))
		for key, branch := range expression.cases {
			child, ok := compileOutputPlan(branch)
			if !ok {
				return nil, false
			}
			plan.collections.cases[key] = child
			plan.mergeRequirements(child, true)
		}
	}
	switch expression.op {
	case "exists", "present", "type", "is_integer", "is_integral":
		plan.borrowsScalarInput = canBorrowScalarRead(expression.source)
	case "equal":
		if len(expression.items) == 2 {
			left, right := expression.items[0], expression.items[1]
			plan.borrowsScalarInput = canBorrowScalarRead(left) && isScalarLiteral(right) || canBorrowScalarRead(right) && isScalarLiteral(left)
		}
	}
	expression.outputPlan = plan
	return plan, true
}

func canBorrowScalarRead(expression *compiledExpression) bool {
	return expression != nil && expression.op == "read" &&
		(expression.from == "input" || expression.from == "root" || expression.from == "item" || expression.from == "binding")
}

func isScalarLiteral(expression *compiledExpression) bool {
	return expression.op == "literal" && !expression.value.IsArray() && !expression.value.IsObject()
}

func (plan *compiledOutputPlan) mergeRequirements(child *compiledOutputPlan, hasSameItem bool) {
	if child == nil {
		return
	}
	plan.bindingSlots = max(plan.bindingSlots, child.bindingSlots)
	plan.indexSlots = max(plan.indexSlots, child.indexSlots)
	plan.rootObjectReads = min(objectReuseReads, plan.rootObjectReads+child.rootObjectReads)
	if hasSameItem {
		plan.itemObjectReads = min(objectReuseReads, plan.itemObjectReads+child.itemObjectReads)
	}
	plan.hasStreamWrites = plan.hasStreamWrites || child.hasStreamWrites
	plan.hasCapture = plan.hasCapture || child.hasCapture
	plan.hasSourceCapture = plan.hasSourceCapture || child.hasSourceCapture
	plan.hasRecursion = plan.hasRecursion || child.hasRecursion
	plan.hasNativeTarget = plan.hasNativeTarget || child.hasNativeTarget
	plan.hasOutputStreamRead = plan.hasOutputStreamRead || child.hasOutputStreamRead
	plan.hasEncodingStateRead = plan.hasEncodingStateRead || child.hasEncodingStateRead
}

type plannedOutput struct {
	output JSONOutput
	bytes  int
}

func (value plannedOutput) materialize(ctx context.Context) (Value, error) {
	return value.materializeWithin(ctx, nil)
}

func (value plannedOutput) materializeWithin(ctx context.Context, cache *semanticCache) (Value, error) {
	if value.output.node == nil {
		return value.output.value, nil
	}
	// Cancellation belongs to the same expression boundaries as the original
	// evaluator. Final materialization must not change its error precedence.
	return value.output.encodeWithin(context.WithoutCancel(ctx), cache)
}

func (plan *compiledOutputPlan) isExecutable() bool {
	if plan.opcode != documentKernel {
		return true
	}
	switch plan.expression.op {
	case "index_values", "index_size", "index", "is_carrier":
		return true
	default:
		return false
	}
}

func (value plannedOutput) normalizeForContainer(cache *semanticCache) plannedOutput {
	if value.output.node == nil {
		value.output.value = cache.normalize(value.output.value)
		value.output.embeddedRoot = false
		value.bytes = value.output.value.Len()
	}
	return value
}

func reservePlannedItems(node *jsonOutputNode, capacity int) {
}

func appendPlannedItem(node *jsonOutputNode, value plannedOutput, cache *semanticCache) int {
	value = value.normalizeForContainer(cache)
	bytes := value.bytes
	if len(node.directItems()) != 0 {
		bytes++
	}
	node.appendDirectItem(value.output)
	return bytes
}

// --- plan_projection.go ---

func (expression *expressionOperands) projectObject(source JSONOutput) (plannedOutput, error) {
	fields, err := expression.selectProjectionFields(source)
	if err != nil {
		return plannedOutput{}, err
	}
	return projectedObjectOutput(fields), nil
}

func projectedObjectOutput(fields []jsonOutputField) plannedOutput {
	output := finishCoreOutput(&jsonOutputNode{object: true, hasCanonicalKeys: true, hasSortedFields: true, fields: fields})
	return plannedOutput{output: output, bytes: output.node.encodedBytes}
}

func (expression *expressionOperands) selectProjectionFields(source JSONOutput) ([]jsonOutputField, error) {
	if source.node == nil {
		fields, err := source.value.readOutputFields(expression.keys, expression.policy == "include")
		if err != nil {
			return nil, fmt.Errorf("%s/source: %w", expression.diagnosticPath(), err)
		}
		return fields, nil
	}
	fields, err := plannedObjectFields(source)
	if err != nil {
		return nil, fmt.Errorf("%s/source: %w", expression.diagnosticPath(), err)
	}
	isInclude := expression.policy == "include"
	capacity := len(fields)
	if isInclude {
		capacity = min(capacity, len(expression.keys))
	}
	selected := make([]jsonOutputField, 0, capacity)
	for _, field := range fields {
		_, isSelected := slices.BinarySearch(expression.keys, field.key)
		if isSelected == isInclude {
			selected = append(selected, field)
		}
	}
	return selected, nil
}

// --- plan_reject.go ---

type declaredRejectionError struct {
	diagnostic RejectDiagnostic
	reason     string
}

func (failure *declaredRejectionError) Error() string {
	return fmt.Sprintf("%s at %s: %s", failure.diagnostic.Code, failure.diagnostic.Path, failure.reason)
}

func (failure *declaredRejectionError) issue(identity Identity, direction Direction) ConversionIssue {
	diagnostic := failure.diagnostic
	if diagnostic.Direction != "" {
		direction = diagnostic.Direction
	}
	return ConversionIssue{Code: diagnostic.Code, Severity: SeverityError, Protocol: identity, Direction: direction,
		Stage: diagnostic.Stage, Path: diagnostic.Path, Reason: failure.reason, Suggestion: diagnostic.Suggestion}
}

// --- plan_runtime.go ---

func decodePlannedCore[T any](ctx context.Context, compiled *Compiled, direction Direction, input Value, options EvaluationContext) (*T, error) {
	tape, arena := borrowVMTape(nil)
	defer releaseVMTape(tape, arena)
	output, err := evaluateCoreSlots(ctx, compiled, direction, input, options, tape)
	if err != nil {
		return nil, err
	}
	// Contract-decoding errors retain their original unwrapped boundary.
	reader := slotCoreReader(output)

	var target *T
	switch any(target).(type) {
	case *Request:
		result, err := decodeSlot(tape, output, reader, writeSlotRequest, decodeCoreRequestOutputWithin)
		if err == nil && tape.reader.cache != nil {
			documentMetricsOwner(ctx).mergeFactsCache(tape.reader.cache)
		}
		return any(result).(*T), err
	case *Response:
		result, err := decodeSlot(tape, output, reader, writeSlotResponse, decodeCoreResponseOutputWithin)
		if err == nil && tape.reader.cache != nil {
			documentMetricsOwner(ctx).mergeFactsCache(tape.reader.cache)
		}
		return any(result).(*T), err
	default:
		panic("core output plan requires a request or response destination")
	}
}

func prepareCoreOutputEvaluation(ctx context.Context, compiled *Compiled, direction Direction, input Value, options EvaluationContext) (evaluation, Limits, error) {
	if err := ctx.Err(); err != nil {
		return evaluation{}, Limits{}, err
	}
	inputLimits, outputLimits, workLimits := compiled.mappingLimits(ctx, direction)
	mapping := compiled.mappings[direction]

	options = options.withInputView(input)
	options.inputView.observe(ctx, direction, "producer")
	if validator, ok := compiled.wireContracts[direction].contextValidator.(*specWireValidator); ok && options.wireValidation != nil {
		options.inputView.primeWireShape(ctx, validator.schema, inputLimits)
	}

	if err := options.inputView.checkResources(ctx, input, inputLimits, "mapping_input"); err != nil {
		return evaluation{}, Limits{}, err
	}
	if err := mapping.input.validate(input, "/input", inputLimits); err != nil {
		return evaluation{}, Limits{}, err
	}
	contextValue := options.inputView.context
	if options.inputView.frameReceipt() == nil {
		var err error
		contextValue, err = EncodeValue(options.Values)
		if err != nil {
			return evaluation{}, Limits{}, err
		}
	}
	state := evaluation{ctx: ctx, input: input, root: input, context: contextValue, inputView: options.inputView, runtime: bindEvaluationRuntime(compiled, direction, options), streamSlots: options.packageTransaction.values(), streamTransaction: options.packageTransaction, valueReader: options.valueReader, budget: &evaluationBudget{limits: workLimits, stepLimit: compiled.limits.Nodes}}
	if owner := documentMetricsOwner(ctx); owner != nil {
		owner.mu.Lock()
		state.cache = owner.cloneFactsCache(workLimits)
		owner.mu.Unlock()
		if state.cache == nil {
			state.cache = &semanticCache{limits: workLimits}
		}
	}

	state.capture = compiled.newNativeCapture(direction, options)
	state.objectReader = state.inputView.objectReader()
	state.valueReader = &state.inputView.borrowed
	if err := compiled.preparePackageState(direction, state, inputLimits, options, nil); err != nil {
		return evaluation{}, Limits{}, err
	}
	return state, outputLimits, nil
}

func checkPlannedOutputLimits(output plannedOutput, limits Limits, domain string) error {
	return checkOutputResourceBudget(output.bytes, limits, domain, func(meter *valueTokenMeter) error {
		return meter.visitOutput(output.output)
	})
}

func checkOutputResourceBudget(bytes int, limits Limits, domain string, visit func(*valueTokenMeter) error) error {
	meter := valueTokenMeter{limits: limits, domain: domain}
	if bytes > limits.BufferBytes {
		return resourceFailure(domain, "bytes", limits.BufferBytes, bytes)
	}
	return visit(&meter)
}

func (meter *valueTokenMeter) visitOutput(output JSONOutput) error {
	if output.node == nil {
		if output.leafFacts != nil {
			return output.leafFacts.tokens.apply(meter)
		}
		return meter.scan(output.value.raw)
	}

	if err := meter.consume(1); err != nil {
		return err
	}
	if output.node.object {
		count := output.node.fieldCount()
		for index := range count {
			field := output.node.fieldAt(index)
			if err := meter.consume(0); err != nil {
				return err
			}
			if err := meter.visitOutput(field.value); err != nil {
				return err
			}
		}
	} else {
		items, _ := newScalarArrayReader(output)
		for item, more := items.next(); more; item, more = items.next() {
			if err := meter.visitOutput(item); err != nil {
				return err
			}
		}
	}
	return meter.consume(-1)
}

// --- plan_scalar.go ---

var scalarInputReader = valueReader{isBorrowed: true}

func plannedLeaf(value Value) plannedOutput {
	return plannedOutput{JSONLeaf(value), value.Len()}
}

func readPlannedString(output JSONOutput) (string, error) {
	if output.node != nil {
		return "", fmt.Errorf("expected a string")
	}
	return readString(output.value)
}

func readPlannedBoolean(output JSONOutput) (bool, error) {
	if output.node != nil {
		return false, fmt.Errorf("expected a boolean")
	}
	return readBoolean(output.value)
}

func (expression *expressionOperands) readValue(state *evaluation) (plannedOutput, error) {
	root := state.input
	switch expression.from {
	case "root":
		root = state.root
	case "item":
		root = state.item
	case "context":
		if state.control != nil {
			value, err := state.control.readContext(expression.pointer)
			if err != nil {
				return plannedOutput{}, fmt.Errorf("%s: %w", expression.diagnosticPath(), err)
			}
			if expression.isRequired && value.IsZero() {
				return plannedOutput{}, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
			}
			return plannedLeaf(value), nil
		}
		root = state.context
	case "runtime":
		if !state.runtime.isBound {
			return plannedOutput{}, fmt.Errorf("runtime metadata is not bound")
		}
		if expression.pointer[0] == "encoding" {
			// The compiler installs a transaction for this read. This is an
			// encoding fact, never a proof of successful network delivery.
			return plannedLeaf(coreBoolean(state.streamTransaction.hasRendered)), nil
		}
		if expression.pointer[0] == "continuation" {
			if state.runtime.continuation == nil {
				return plannedLeaf(Value{raw: "[]"}), nil
			}
			return state.runtime.continuation.tokenOutput(), nil
		}
		if expression.pointer[0] == "clientOutput" {
			var value JSONOutput
			var err error
			if state.runtime.clientOutput != nil {
				value, err = readCoreClientOutput(*state.runtime.clientOutput, expression.pointer[1:], state.cache)
			}
			if err == nil && expression.isRequired && value.IsZero() {
				return plannedOutput{}, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
			}
			return plannedOutput{output: value, bytes: normalizedOutputBytes(value)}, err
		}
		if expression.pointer[0] == "nativeFrame" {
			if state.runtime.observedNativeFrame.IsZero() {
				return plannedOutput{}, fmt.Errorf("native observation frame is not bound")
			}
			value, err := readValuePointerWithObjectReader(state.runtime.observedNativeFrame, expression.pointer[1:], state.valueReader.forParent(state.runtime.observedNativeFrame), state.objectReader)
			if err == nil && expression.isRequired && value.IsZero() {
				return plannedOutput{}, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
			}
			return plannedLeaf(value), err
		}
		if expression.pointer[0] == "scope" {
			return plannedLeaf(StringValue(state.runtime.scopeModel)), nil
		}
		if expression.pointer[0] == "operation" {
			if state.runtime.operation == nil {
				return plannedOutput{}, operationMetadataError("/operation", "operation metadata is not bound")
			}
			if expression.pointer[1] == "id" {
				return plannedLeaf(state.runtime.operation.id), nil
			}
			return plannedLeaf(state.runtime.operation.startedAt), nil
		}
		if expression.pointer[0] == "frame" {
			if !state.runtime.hasFrameUsage {
				return plannedOutput{}, operationMetadataError("/frame/usage", "source frame usage observation is not bound")
			}
			var value JSONOutput
			var err error
			if state.runtime.frameUsage != nil {
				value, err = readCoreUsage(*state.runtime.frameUsage, expression.pointer[2:], state.cache)
			}
			if err == nil && expression.isRequired && value.IsZero() {
				return plannedOutput{}, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
			}
			return plannedOutput{output: value, bytes: normalizedOutputBytes(value)}, err
		}
		if expression.pointer[0] == "emission" {
			state.budget.hasReadOutputStream = true
			return plannedLeaf(coreInteger(int64(state.runtime.emissionOffset))), nil
		}
		if expression.pointer[0] == "delivered" {
			output, err := state.runtime.deliveredItems()
			if err != nil {
				return plannedOutput{}, err
			}
			if output != nil {
				state.budget.hasReadOutputStream = true
			}
			if output == nil || !output.delivered.hasItemIndex {
				if expression.isRequired {
					return plannedOutput{}, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
				}
				return plannedOutput{}, nil
			}
			return plannedLeaf(coreInteger(output.delivered.maxItemIndex)), nil
		}
		if expression.pointer[0] == "stream" {
			value, err := state.runtime.readOutputStream(expression.pointer[1])
			if err == nil {
				state.budget.hasReadOutputStream = true
			}
			if err == nil && expression.isRequired && value.output.IsZero() {
				return plannedOutput{}, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
			}
			return value, err
		}
		return plannedLeaf(coreBoolean(state.runtime.isInterleavedThinking)), nil
	}
	value, err := readValuePointerWithObjectReader(root, expression.pointer, state.valueReader.forParent(root), state.objectReader)
	if err != nil {
		return plannedOutput{}, fmt.Errorf("%s: %w", expression.diagnosticPath(), err)
	}
	if expression.isRequired && value.IsZero() {
		return plannedOutput{}, fmt.Errorf("%s: required field is absent", expression.diagnosticPath())
	}
	return plannedLeaf(value), nil
}

func (expression *expressionOperands) applyScalar(operand Value, limits Limits) (Value, error) {
	switch expression.op {
	case "cast":
		return castValue(operand, expression.to)
	case "utf16_length":
		text, err := readComparisonText(JSONLeaf(operand))
		if err != nil {
			return Value{}, err
		}
		return coreInteger(int64(utf16TextLength(text))), nil
	case "is_integer", "is_integral":
		if jsonValueKind(operand) != "number" {
			return coreBoolean(false), nil
		}
		if expression.op == "is_integral" {
			return coreBoolean(isIntegralNumber(operand.raw)), nil
		}
		_, err := decodeInteger(operand)
		return coreBoolean(err == nil), nil
	case "parse_json":
		value, err := parseScalarJSON(operand)
		if err != nil {
			return Value{}, err
		}
		if err := checkValueLimits(value, limits); err != nil {
			return Value{}, err
		}
		return value, nil
	case "stringify_json":
		if operand.IsZero() {
			return Value{}, fmt.Errorf("%s: cannot stringify missing JSON", expression.diagnosticPath())
		}
		return StringValue(operand.raw), nil
	case "strip_prefix", "trim_prefix", "lower", "quote_string", "has_prefix", "contains", "has_control", "matches_charset":
		text, err := readString(operand)
		if err != nil {
			return Value{}, err
		}
		switch expression.op {
		case "lower":
			return StringValue(strings.ToLower(text)), nil
		case "has_control":
			return coreBoolean(strings.IndexFunc(text, unicode.IsControl) >= 0), nil
		case "quote_string":
			return StringValue(strconv.Quote(text)), nil
		case "has_prefix":
			return coreBoolean(strings.HasPrefix(text, expression.literalText)), nil
		case "contains":
			return coreBoolean(strings.Contains(text, expression.literalText)), nil
		case "matches_charset":
			return coreBoolean(hasOnlyCharacters(text, expression.keys)), nil
		}
		prefix := expression.literalText
		if expression.op == "strip_prefix" && !strings.HasPrefix(text, prefix) {
			return Value{}, fmt.Errorf("string does not have the declared prefix")
		}
		return StringValue(strings.TrimPrefix(text, prefix)), nil
	}
	return Value{}, fmt.Errorf("unsupported scalar kernel %s", expression.op)
}

func parseScalarJSON(operand Value) (Value, error) {
	value, _, err := parseScalarJSONText(operand, ownedJSONText)
	return value, err
}

func parseScalarJSONText(operand Value, ownership jsonTextOwnership) (Value, bool, error) {
	text, borrowed, err := readJSONText(operand, ownership)
	if err != nil {
		return Value{}, false, err
	}
	if !jsonutil.Valid([]byte(text)) {
		return Value{}, false, fmt.Errorf("invalid JSON value")
	}
	return Value{raw: text}, borrowed, nil
}

func hasOnlyCharacters(text string, characters []string) bool {
	for _, character := range text {
		if _, hasCharacter := slices.BinarySearch(characters, string(character)); !hasCharacter {
			return false
		}
	}
	return true
}

// Compare planned containers without serializing their payloads. Raw leaves
// retain the existing exact-number and decoded-string equality rules.
func comparePlannedOutputs(left, right JSONOutput) (bool, error) {
	return compareObservedPlannedOutputs(left, right, nil, EngineRegion{})
}

func compareObservedPlannedOutputs(left, right JSONOutput, trace *MaterializationTrace, region EngineRegion) (bool, error) {
	if left.node == nil && right.node == nil {
		if left.embeddedRoot && (left.leafFacts == nil || !left.leafFacts.stable) {
			left.value.raw = compactValueString(left.value.raw)
		}
		if right.embeddedRoot && (right.leafFacts == nil || !right.leafFacts.stable) {
			right.value.raw = compactValueString(right.value.raw)
		}
		if left.value != right.value && (left.value.IsObject() && right.value.IsObject() || left.value.IsArray() && right.value.IsArray()) {
			if trace != nil {
			}
			return equalDocumentSpans(left.value, right.value), nil
		}
		return equalValues(left.value, right.value), nil
	}
	isObject := left.node != nil && left.node.object || left.node == nil && left.value.IsObject()
	if isObject {
		first, err := newDocumentEqualityMembers(left)
		if err != nil {
			return false, nil
		}
		second, err := newDocumentEqualityMembers(right)
		if err != nil || first.count != second.count {
			return false, nil
		}
		for index := range first.count {
			field, other := first.at(index), second.at(index)
			if field.key != other.key {
				return false, nil
			}
			if equal, err := compareObservedPlannedOutputs(field.value, other.value, trace, region); err != nil || !equal {
				return false, err
			}
		}
		return true, nil
	}
	first, err := newScalarArrayReader(left)
	if err != nil {
		return false, nil
	}
	second, err := newScalarArrayReader(right)
	if err != nil {
		return false, nil
	}
	for {
		leftItem, hasLeft := first.next()
		rightItem, hasRight := second.next()
		if !hasLeft || !hasRight {
			return hasLeft == hasRight, nil
		}
		if equal, err := compareObservedPlannedOutputs(leftItem, rightItem, trace, region); err != nil || !equal {
			return false, err
		}
	}
}

type documentEqualityMembers struct {
	node   *jsonOutputNode
	fields []jsonOutputField
	count  int
}

func newDocumentEqualityMembers(output JSONOutput) (documentEqualityMembers, error) {
	if node := output.node; node != nil && node.object && node.hasCanonicalKeys && node.hasSortedFields {
		return documentEqualityMembers{node: node, count: node.fieldCount()}, nil
	}
	fields, err := plannedObjectMembers(output, true)
	return documentEqualityMembers{fields: fields, count: len(fields)}, err
}

func (members documentEqualityMembers) at(index int) jsonOutputField {
	if members.node != nil {
		return members.node.fieldAt(index)
	}
	return members.fields[index]
}

func appendJoinedText(result *strings.Builder, output JSONOutput, limit int) error {
	text, err := readComparisonText(output)
	if err != nil {
		return err
	}
	if result.Len()+len(text) > limit {
		return resourceFailure("evaluation", "bytes", limit, result.Len()+len(text))
	}
	result.WriteString(text)
	return nil
}

func (expression *expressionOperands) keyedArrayOutput(state evaluation, source plannedOutput) (plannedOutput, error) {
	items, keys, err := expression.selectKeyedItems(source.output)
	if err != nil {
		return plannedOutput{}, err
	}
	if expression.op == "associate" {
		return expression.associateItems(items, keys, state.cache)
	}
	order := make([]int, len(items))
	for index := range order {
		order[index] = index
	}
	decoded := decodeDocumentSortKeys(keys)
	if err := expression.validateDocumentSortKeys(decoded); err != nil {
		return plannedOutput{}, err
	}
	sort.SliceStable(order, func(left, right int) bool {
		comparison, _ := compareDocumentSortKeys(decoded[order[left]], decoded[order[right]])
		return comparison < 0
	})
	node := &jsonOutputNode{}
	reservePlannedItems(node, len(items))
	bytes := 2
	for _, index := range order {
		bytes += appendPlannedItem(node, plannedOutput{items[index], normalizedOutputBytes(items[index])}, state.cache)
	}
	return plannedOutput{JSONOutput{node: node}, bytes}, nil
}

func decodeDocumentSortKeys(keys []JSONOutput) []documentSortKey {
	decoded := make([]documentSortKey, len(keys))
	for index, key := range keys {
		decoded[index] = decodeDocumentSortKey(key)
	}
	return decoded
}

func (expression *expressionOperands) validateDocumentSortKeys(keys []documentSortKey) error {
	for index := 1; index < len(keys); index++ {
		if _, err := compareDocumentSortKeys(keys[0], keys[index]); err != nil {
			return fmt.Errorf("%s/key: %w", expression.diagnosticPath(), err)
		}
	}
	return nil
}

func (expression *expressionOperands) selectKeyedItems(output JSONOutput) ([]JSONOutput, []JSONOutput, error) {
	items, err := plannedArrayItems(output)
	if err != nil {
		return nil, nil, err
	}
	keys := make([]JSONOutput, len(items))
	for index, item := range items {
		key, err := readOutputPointer(item, expression.pointer, &valueReader{})
		if err != nil {
			return nil, nil, err
		}
		if key.IsZero() {
			return nil, nil, fmt.Errorf("%s/key: key is missing", expression.diagnosticPath())
		}
		keys[index] = key
	}
	return items, keys, nil
}

func (expression *expressionOperands) associateItems(items, keys []JSONOutput, cache *semanticCache) (plannedOutput, error) {
	fields, err := expression.selectAssociatedFields(items, keys, cache)
	if err != nil {
		return plannedOutput{}, err
	}
	output := JSONObject(fields)
	return plannedOutput{output, normalizedOutputBytes(output)}, nil
}

func (expression *expressionOperands) selectAssociatedFields(items, keys []JSONOutput, cache *semanticCache) (map[string]JSONOutput, error) {
	fields := make(map[string]JSONOutput, len(items))
	for index, item := range items {
		key, err := readPlannedString(keys[index])
		if err != nil || key == "" {
			return nil, fmt.Errorf("%s/key: association requires a nonempty string", expression.diagnosticPath())
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("%s: duplicate association key", expression.diagnosticPath())
		}
		value := plannedOutput{item, normalizedOutputBytes(item)}.normalizeForContainer(cache)
		fields[key] = value.output
	}
	return fields, nil
}

// --- plan_scalar_array.go ---

type scalarArrayReader struct {
	raw           string
	node          *jsonOutputNode
	offset        int
	embedded      bool
}

func newScalarArrayReader(output JSONOutput) (scalarArrayReader, error) {
	if output.node != nil {
		if output.node.object {
			return scalarArrayReader{}, fmt.Errorf("expected an array")
		}
		return scalarArrayReader{node: output.node}, nil
	}
	if !output.value.IsArray() {
		return scalarArrayReader{}, fmt.Errorf("expected an array")
	}
	raw := strings.TrimSpace(output.value.raw)
	return scalarArrayReader{raw: raw, offset: skipJSONSpace(raw, 1), embedded: output.embeddedRoot}, nil
}

func (reader *scalarArrayReader) next() (JSONOutput, bool) {
	if reader.raw == "" {
		if reader.offset == reader.node.itemCount() {
			return JSONOutput{}, false
		}
		item := reader.node.itemAt(reader.offset)
		reader.offset++
		return item, true
	}
	if reader.raw[reader.offset] == ']' {
		return JSONOutput{}, false
	}
	end := jsonValueEnd(reader.raw, reader.offset)
	item := JSONLeaf(Value{raw: reader.raw[reader.offset:end]})
	item.embeddedRoot = reader.embedded
	reader.offset = skipJSONSpace(reader.raw, end)
	if reader.raw[reader.offset] == ',' {
		reader.offset = skipJSONSpace(reader.raw, reader.offset+1)
	}
	return item, true
}

func countPlannedArray(output JSONOutput) (int, error) {
	if output.node != nil {
		if output.node.object {
			return 0, fmt.Errorf("expected an array")
		}
		return output.node.itemCount(), nil
	}
	reader, err := newScalarArrayReader(output)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, ok := reader.next(); ok; _, ok = reader.next() {
		count++
	}
	return count, nil
}

// --- plan_scalar_equality.go ---

func equalDocumentSpans(left, right Value) bool {
	kind := jsonValueKind(left)
	if kind != jsonValueKind(right) {
		return false
	}
	switch kind {
	case "object":
		first, ok := documentEqualityObject(left.raw)
		if !ok {
			return false
		}
		second, ok := documentEqualityObject(right.raw)
		if !ok || len(first) != len(second) {
			return false
		}
		for key, value := range first {
			other, found := second[key]
			if !found || !equalDocumentSpans(value, other) {
				return false
			}
		}
		return true
	case "array":
		first, _ := newScalarArrayReader(JSONLeaf(left))
		second, _ := newScalarArrayReader(JSONLeaf(right))
		for {
			value, hasFirst := first.next()
			other, hasSecond := second.next()
			if !hasFirst || !hasSecond {
				return hasFirst == hasSecond
			}
			if !equalDocumentSpans(value.value, other.value) {
				return false
			}
		}
	case "number":
		first, firstValid := exactNumber(strings.TrimSpace(left.raw))
		second, secondValid := exactNumber(strings.TrimSpace(right.raw))
		return firstValid && secondValid && first.Cmp(second) == 0
	case "string":
		first, firstErr := readComparisonString(left)
		second, secondErr := readComparisonString(right)
		return firstErr == nil && secondErr == nil && first == second
	default:
		return equalValues(left, right)
	}
}

func documentEqualityObject(raw string) (map[string]Value, bool) {
	raw = strings.TrimSpace(raw)
	fields := make(map[string]Value)
	for offset := skipJSONSpace(raw, 1); raw[offset] != '}'; {
		end := jsonStringEnd(raw, offset)
		key, err := readComparisonString(Value{raw: raw[offset:end]})
		if err != nil {
			return nil, false
		}
		offset = skipJSONSpace(raw, skipJSONSpace(raw, end)+1)
		end = jsonValueEnd(raw, offset)
		fields[key] = Value{raw: raw[offset:end]}
		offset = skipJSONSpace(raw, end)
		if raw[offset] == ',' {
			offset = skipJSONSpace(raw, offset+1)
		}
	}
	return fields, true
}

// --- plan_slots.go ---

type coreFieldID uint16

var vmTapePool = sync.Pool{New: func() any { return new(vmTape) }}

type streamVMArena struct {
	busy      sync.Mutex
	tape      vmTape
	runtime   vmRuntime
	inputBusy sync.Mutex
	input     inputView
}

func borrowVMTape(owner *EvaluationState) (*vmTape, *streamVMArena) {
	if owner != nil && owner.vmArena != nil && owner.vmArena.busy.TryLock() {
		arena := owner.vmArena
		arena.tape.runtime = &arena.runtime
		return &arena.tape, arena
	}
	return vmTapePool.Get().(*vmTape), nil
}

func releaseVMTape(tape *vmTape, arena *streamVMArena) {
	tape.reset()
	if arena != nil {
		arena.busy.Unlock()
		return
	}
	vmTapePool.Put(tape)
}

func (state *evaluation) acceptsVMTape() bool {
	return state.documentTrace == nil &&
		(state.nativeRegions == nil || !state.nativeRegions.isBaseline) &&
		state.budget.limits.BufferBytes < 1<<31 && state.budget.limits.Nodes < 1<<24 && state.budget.stepLimit < 1<<24
}

func slotCoreReader(slot vmVal) *valueReader {
	if slot.isContainer() {
		return &valueReader{minimumSharedBytes: requestViewMinBytes, requireCapturedOrigins: true}
	}
	return capturedCoreReader(slot.scalarOutput())
}

func writeSlotArray[T any](tape *vmTape, slot vmVal, target *[]T, reader *valueReader, write func(*vmTape, vmVal, *T, *valueReader) error) error {
	group := tape.container(slot)
	*target = make([]T, group.count)
	position := group.first
	for index := range *target {
		item := tape.item(position)
		if err := write(tape, item.value, &(*target)[index], reader); err != nil {
			return err
		}
		position = item.next
	}
	return nil
}

func writeSlotMap[T any, M ~map[string]T](tape *vmTape, slot vmVal, target *M, reader *valueReader, write func(*vmTape, vmVal, *T, *valueReader) error) error {
	group := tape.container(slot)
	if *target == nil {
		*target = make(M, group.count)
	}
	for position := group.first; position != 0; {
		item := tape.item(position)
		key := ownCoreMapKey(tape.program.fieldKeys[item.key].key)
		child := (*target)[key]
		if err := write(tape, item.value, &child, reader); err != nil {
			return err
		}
		(*target)[key] = child
		position = item.next
	}
	return nil
}

func writeSlotValueWithin(tape *vmTape, slot vmVal, target *Value, reader *valueReader) error {
	if !slot.isContainer() {
		return assignCoreValue(slot.scalarOutput(), target, reader)
	}
	cache := tape.reader.cache
	parts := jsonOutputParts{cache: cache}
	var meter valueTokenMeter
	if cache != nil && slot.bytes() >= semanticCacheMinBytes {
		meter = valueTokenMeter{limits: cache.limits, domain: "semantic"}
		parts.meter = &meter
	}
	value, err := tape.write(context.Background(), slot, &parts, nil)
	if err == nil && cache != nil && parts.meter != nil && parts.meterErr == nil && parts.frameStable && value.Len() >= semanticCacheMinBytes {
		cache.store(value, semanticValueEntry{
			metrics:       semanticMetrics{bytes: value.Len(), nodes: parts.meter.nodes, depth: parts.meter.maxDepth},
			hasMetrics:    true,
			normalized:    value,
			hasNormalized: true,
			stable:        true,
		})
	}
	*target = value
	return err
}

func writeSlotUsageValue(tape *vmTape, slot vmVal, target *Value, reader *valueReader) error {
	if !slot.isContainer() {
		return assignCoreUsageValue(slot.scalarOutput(), target, reader)
	}
	return writeSlotValueWithin(tape, slot, target, reader)
}

func (compiled *Compiled) finishPackageSlots(ctx context.Context, direction Direction, tape *vmTape, slot vmVal, reader *valueReader) error {
	if !slot.isContainer() {
		return compiled.finishPackageCoreOutput(ctx, direction, tape.output(slot), reader)
	}
	check := func(value vmVal, index int) error {
		var version JSONOutput
		var err error
		if value.tag() == vmObject {
			version = tape.output(tape.objectField(value, "schemaVersion"))
		} else {
			version, err = readOutputPointer(tape.output(value), []string{"schemaVersion"}, reader)
		}
		path := "/schemaVersion"
		if index >= 0 {
			path = "/" + strconv.Itoa(index) + path
		}
		return compiled.checkPackageVersion(direction, version, err, path)
	}
	mapping := compiled.mappings[direction]
	if mapping.isEventBatch {
		if slot.tag() != vmArray {
			return fmt.Errorf("expected an array")
		}
		group := tape.container(slot)
		if group.count == 0 && !mapping.canDeferEvents {
			return compiled.packageCoreShapeError(direction, "package event batch must contain at least one core event")
		}
		index := 0
		for position := group.first; position != 0; index++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			item := tape.item(position)
			if err := check(item.value, index); err != nil {
				return err
			}
			position = item.next
		}
	} else {
		if isEventDecoder(direction) && slot.tag() != vmObject {
			return compiled.packageCoreShapeError(direction, "package event mapping requires one core event object per wire frame")
		}
		if err := check(slot, -1); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func evaluateCoreSlots(ctx context.Context, compiled *Compiled, direction Direction, input Value, options EvaluationContext, tape *vmTape) (vmVal, error) {
	fail := func(err error) (vmVal, error) { return vmVal{}, compiled.mappingError(direction, err) }
	state, limits, err := prepareCoreOutputEvaluation(ctx, compiled, direction, input, options)
	if err != nil {
		return fail(err)
	}
	state.observeDocument(ctx, direction)
	program := compiled.mappings[direction].executable
	root := bindRuntimeExpression(program, 0)
	if !root.isBound() {
		return fail(fmt.Errorf("mapping has no admitted instruction root"))
	}
	var output vmVal
	if state.acceptsVMTape() {
		tape.initBindings(program, root.root, &state)
		output, err = program.execRegisters(root.root, &state, false, nil, tape)
	} else {
		var planned plannedOutput
		planned, err = root.build(state)
		output = vmRegister(planned)
	}
	if err != nil {
		return fail(err)
	}
	if state.cache != nil {
		documentMetricsOwner(ctx).mergeFactsCache(state.cache)
	}
	if output.absent() {
		return fail(fmt.Errorf("mapping omitted its entire output"))
	}
	if err := checkOutputResourceBudget(output.bytes(), limits, "mapping_output", func(meter *valueTokenMeter) error {
		return tape.visit(output, meter)
	}); err != nil {
		return fail(err)
	}
	if err := compiled.finishPackageSlots(ctx, direction, tape, output, state.valueReader); err != nil {
		return fail(err)
	}
	state.bindings = nil
	if state.capture != nil {
		state.capture.bindings = nil
	}
	if err := options.packageTransaction.stage(state, true); err != nil {
		return fail(err)
	}
	return output, nil
}

func decodeSlot[T any](tape *vmTape, slot vmVal, reader *valueReader, write func(*vmTape, vmVal, *T, *valueReader) error, diagnostic func(JSONOutput, *valueReader) (*T, error)) (*T, error) {
	if !slot.isContainer() {
		return diagnostic(tape.output(slot), reader)
	}
	result := new(T)
	if err := write(tape, slot, result, reader); err != nil {
		_, exact := diagnostic(tape.output(slot), reader)
		if exact != nil {
			return nil, exact
		}
		return nil, fmt.Errorf("typed Core slot rejected a valid contract: %w", err)
	}
	return result, nil
}

// --- plan_text_compare.go ---

func readTextParts(state evaluation, output JSONOutput) ([]string, error) {
	if plannedJSONType(output) == "string" {
		text, err := readComparisonText(output)
		if err != nil {
			return nil, err
		}
		if len(text) > state.budget.limits.BufferBytes {
			return nil, resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, len(text))
		}
		return []string{text}, nil
	}
	items, err := newScalarArrayReader(output)
	if err != nil {
		return nil, err
	}
	var parts []string
	bytes := 0
	for item, more := items.next(); more; item, more = items.next() {
		if err := state.advance(); err != nil {
			return nil, err
		}
		text, err := readComparisonText(item)
		if err != nil {
			return nil, err
		}
		bytes += len(text)
		if bytes > state.budget.limits.BufferBytes {
			return nil, resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, bytes)
		}
		parts = append(parts, text)
	}
	return parts, nil
}

func readComparisonText(output JSONOutput) (string, error) {
	if output.node != nil {
		return "", fmt.Errorf("expected a string")
	}
	return readComparisonString(output.value)
}

// Chunk boundaries carry no text semantics. Each slice is consumed in place;
// unequal prefixes cannot hide an invalid later member because parsing is done.
func equalTextParts(left, right []string) bool {
	var first, second string
	for {
		for first == "" && len(left) != 0 {
			first, left = left[0], left[1:]
		}
		for second == "" && len(right) != 0 {
			second, right = right[0], right[1:]
		}
		if first == "" || second == "" {
			return first == second
		}
		length := min(len(first), len(second))
		if first[:length] != second[:length] {
			return false
		}
		first, second = first[length:], second[length:]
	}
}

// --- plan_usage.go ---

type declaredCheckError struct{ err error }

func (failure *declaredCheckError) Error() string { return failure.err.Error() }
func (failure *declaredCheckError) Unwrap() error { return failure.err }

func checkPlannedUsage(state evaluation, value plannedOutput) (plannedOutput, error) {
	if value.output.IsZero() {
		return value, nil
	}
	if err := checkUsageOutput(value.output, state.valueReader); err != nil {
		// Preserve the canonical diagnostic while attributing this invocation.
		var failure *ConversionError
		if errors.As(err, &failure) {
			issues := append([]ConversionIssue(nil), failure.Issues...)
			for index := range issues {
				issues[index].Protocol, issues[index].Direction = Identity{}, ""
				issues[index].Stage = "core.usage"
				issues[index].Suggestion = "Correct the usage counters or the mapping that produced them."
			}
			err = &ConversionError{Cause: err, Issues: issues, CandidateOnly: failure.CandidateOnly}
			return plannedOutput{}, &declaredCheckError{err: err}
		}
		return plannedOutput{}, err
	}
	return value, nil
}

func checkUsageOutput(output JSONOutput, reader *valueReader) error {
	if coreOutputIsNull(output) {
		return nil
	}
	fields, err := newCoreObjectIterator(output)
	if err != nil {
		return err
	}
	reader = coreOutputReader(output, reader)
	var usage Usage
	var speed, executions, attribution, billing JSONOutput
	for {
		field, ok, err := fields.next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		switch foldedCoreField(field.key, []string{"executionSpeed", "executions", "attribution", "cacheBilling"}) {
		case "executionSpeed":
			speed = field.value
		case "executions":
			executions = field.value
		case "attribution":
			attribution = field.value
		case "cacheBilling":
			billing = field.value
		default:
			if err := writeCoreUsageField(field, &usage, reader); err != nil {
				return err
			}
		}
	}
	return validateUsageArithmeticRegions(&usage, speed, executions, attribution, billing)
}

func mergePlannedUsage(state evaluation, operands []plannedOutput) (plannedOutput, error) {
	var merged *Usage
	for _, operand := range operands {
		if operand.output.IsZero() {
			continue
		}
		var update *Usage
		if err := writeCoreUsagePointer(operand.output, &update, coreOutputReader(operand.output, state.valueReader)); err != nil {
			return plannedOutput{}, err
		}
		merged = MergeUsage(merged, update)
	}
	if merged == nil {
		return plannedOutput{}, nil
	}
	output, err := readCoreUsage(*merged, nil, nil)
	if err != nil {
		return plannedOutput{}, err
	}
	return plannedOutput{output: output, bytes: normalizedOutputBytes(output)}, nil
}
