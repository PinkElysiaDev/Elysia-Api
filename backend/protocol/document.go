package protocol

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// --- document_leaf.go ---

type documentTokenReceipt struct {
	nodes     int
	depthAt   []int
	scanError error
}

type documentLeafFacts struct {
	compact    int
	tokens     documentTokenReceipt
	stable     bool
	codecBytes bool
}

func scanDocumentLeaf(raw string, limits Limits, domain string, trace *MaterializationTrace, region EngineRegion) (documentLeafFacts, error) {
	meter := valueTokenMeter{limits: limits, domain: domain}
	return scanDocumentLeafWithin(raw, &meter, trace, region)
}

func scanDocumentLeafWithin(raw string, meter *valueTokenMeter, trace *MaterializationTrace, region EngineRegion) (documentLeafFacts, error) {
	var facts documentLeafFacts
	facts.stable = true
	meter.depthAt = &facts.tokens.depthAt
	visited := 0
	if trace != nil {
		defer func() {
		}()
	}
	for offset := 0; offset < len(raw); {
		visited++
		token := raw[offset]
		offset++
		change := 0
		switch token {
		case ' ', '\t', '\r', '\n':
			facts.stable = false
			continue
		case ':', ',':
			facts.compact++
			continue
		case '{', '[':
			facts.compact++
			change = 1
		case '}', ']':
			facts.compact++
			change = -1
		case '"':
			facts.compact++
			for offset < len(raw) {
				character := raw[offset]
				offset++
				visited++
				facts.compact++
				if character == '"' {
					break
				}
				switch character {
				case '\\':
					if offset < len(raw) {
						offset++
						visited++
						facts.compact++
					}
				case '<', '>', '&':
					facts.compact += 5
					facts.stable = false
				default:
					if character >= utf8.RuneSelf {
						runeValue, size := utf8.DecodeRuneInString(raw[offset-1:])
						offset += size - 1
						visited += size - 1
						facts.compact += size - 1
						if runeValue == '\u2028' || runeValue == '\u2029' {
							facts.compact += 6 - size
							facts.stable = false
						} else if runeValue == utf8.RuneError && size == 1 {
							facts.stable = false
							facts.codecBytes = true
						}
					}
				}
			}
		default:
			facts.compact++
			for offset < len(raw) {
				visited++
				if isDocumentScalarEnd(raw[offset]) {
					break
				}
				offset++
				facts.compact++
			}
		}
		if err := meter.consume(change); err != nil {
			return facts, err
		}
	}
	facts.tokens.nodes = meter.nodes
	return facts, nil
}

func isDocumentScalarEnd(token byte) bool {
	switch token {
	case ' ', '\t', '\r', '\n', ',', ']', '}':
		return true
	}
	return false
}

var unlimitedDocumentLeafLimits = Limits{Depth: math.MaxInt, Nodes: math.MaxInt}

func (receipt documentTokenReceipt) apply(meter *valueTokenMeter) error {
	remaining := meter.limits.Nodes - meter.nodes
	if depth := meter.limits.Depth - meter.depth; depth >= 0 && depth < len(receipt.depthAt) && receipt.depthAt[depth] <= remaining+1 {
		position := receipt.depthAt[depth]
		receipt.applyDepth(meter, position)
		meter.depth = meter.limits.Depth + 1
		meter.nodes += position - 1
		return resourceFailure(meter.domain, "depth", meter.limits.Depth, meter.depth)
	}
	if receipt.nodes > remaining {
		receipt.applyDepth(meter, remaining+1)
		meter.nodes = meter.limits.Nodes + 1
		return resourceFailure(meter.domain, "nodes", meter.limits.Nodes, meter.nodes)
	}
	receipt.applyDepth(meter, receipt.nodes)
	meter.nodes += receipt.nodes
	return receipt.scanError
}

func (receipt documentTokenReceipt) applyDepth(meter *valueTokenMeter, through int) {
	for index, node := range receipt.depthAt {
		if node > through {
			break
		}
		depth := meter.depth + index + 1
		if depth > meter.maxDepth {
			if meter.depthAt != nil {
				*meter.depthAt = append(*meter.depthAt, meter.nodes+node)
			}
			meter.maxDepth = depth
		}
	}
}

// --- document_metrics.go ---

type documentMetrics struct {
	mu    sync.Mutex
	cache semanticCache
}

type documentMetricsKey struct{}

// WithDocumentMetrics attaches a request-scoped policy-independent metrics
// cache for large payloads so decode, conversion, and encode share immutable
// leaf measurements without rescanning multi-megabyte strings.
func WithDocumentMetrics(ctx context.Context, size int) context.Context {
	return withDocumentMetrics(ctx, size)
}

// Small calls retain the allocation-free context path. Cache storage has a hard
// bound independent of an authored expansion budget and is discarded when the
// outer decode/encode call returns; it is never attached to returned Requests.
func withDocumentMetrics(ctx context.Context, size int) context.Context {
	if size < 64<<10 || ctx.Value(documentMetricsKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, documentMetricsKey{}, &documentMetrics{cache: semanticCache{limits: Limits{BufferBytes: 64 << 20, StateItems: 128}}})
}

func documentMetricsOwner(ctx context.Context) *documentMetrics {
	owner, _ := ctx.Value(documentMetricsKey{}).(*documentMetrics)
	return owner
}

func (owner *documentMetrics) measureSemanticValueWithCache(value any, limits Limits, cacheLimits *Limits) (semanticSize, error) {
	if owner == nil {
		return measureSemanticValueWithCache(value, limits, cacheLimits)
	}
	owner.mu.Lock()
	fast := typedMeter{limits: limits, cache: &owner.cache}
	ok, supported := fast.visitGeneratedSemantic(value)
	fits := supported && ok && fast.fits()
	var size semanticSize
	if fits {
		size = semanticSize{semanticMetrics: semanticMetrics{bytes: fast.bytes, nodes: fast.nodes, depth: fast.maxDepth}, maxRawBytes: fast.maxRawBytes, hasMetrics: true}
		if cacheLimits != nil {
			size.cache = owner.cloneFactsCache(*cacheLimits)
		}
	}
	owner.mu.Unlock()
	if fits {
		return size, nil
	}
	return measureSemanticValueWithCache(value, limits, cacheLimits)
}

func (owner *documentMetrics) cloneFactsCache(limits Limits) *semanticCache {
	if owner == nil || owner.cache.size() == 0 {
		return nil
	}
	copy := &semanticCache{limits: limits, inlineCount: owner.cache.inlineCount, retainedBytes: owner.cache.retainedBytes}
	if owner.cache.inline != nil {
		entries := *owner.cache.inline
		copy.inline = &entries
	}
	if len(owner.cache.entries) != 0 {
		copy.entries = make(map[immutableSpan]semanticValueEntry, len(owner.cache.entries))
		for key, entry := range owner.cache.entries {
			copy.entries[key] = entry
		}
	}
	return copy
}

// mergeFactsCache publishes policy-independent identity facts (never normalized
// copies) discovered during decode/conversion back into the request metrics cache.
func (owner *documentMetrics) mergeFactsCache(local *semanticCache) {
	if owner == nil || local == nil || local.size() == 0 {
		return
	}
	owner.mu.Lock()
	owner.mergeFactsCacheLocked(local)
	owner.mu.Unlock()
}

func (owner *documentMetrics) mergeFactsCacheLocked(local *semanticCache) {
	if local == nil || local.size() == 0 {
		return
	}
	mergeEntry := func(key immutableSpan, entry semanticValueEntry) {
		if !entry.hasNormalized || spanIdentity(entry.normalized.raw) != key {
			return
		}
		fact := semanticValueEntry{
			metrics:       entry.metrics,
			hasMetrics:    entry.hasMetrics,
			normalized:    entry.normalized,
			hasNormalized: true,
			stable:        entry.stable,
		}
		owner.cache.store(entry.normalized, fact)
	}
	for index := range local.inlineCount {
		mergeEntry(local.inline[index].value, local.inline[index].entry)
	}
	for key, entry := range local.entries {
		mergeEntry(key, entry)
	}
}

func fitsDocumentMetrics(ctx context.Context, value any, limits Limits) bool {
	_, fits := measureDocumentMetrics(ctx, value, limits)
	return fits
}

// Counts are usable only after a complete successful walk. In particular, an
// identity after must not use a partial byte count from a tighter node budget.
func measureDocumentMetrics(ctx context.Context, value any, limits Limits) (semanticMetrics, bool) {
	owner, _ := ctx.Value(documentMetricsKey{}).(*documentMetrics)
	meter := typedMeter{limits: limits}
	if owner != nil {
		owner.mu.Lock()
		defer owner.mu.Unlock()
		meter.cache = &owner.cache
	}
	if !meter.visitSemantic(value) || !meter.fits() {
		return semanticMetrics{}, false
	}
	return semanticMetrics{bytes: meter.bytes, nodes: meter.nodes, depth: meter.maxDepth}, true
}

func checkDocumentSemantic(ctx context.Context, value any, limits Limits) error {
	if ctx.Value(documentMetricsKey{}) == nil {
		return checkSemanticValue(value, limits)
	}
	if fitsDocumentMetrics(ctx, value, limits) {
		return nil
	}
	// Re-run the established error path to preserve observed counts, paths and
	// precedence when a current budget is tighter than a cached fact.
	return checkSemanticValue(value, limits)
}

func checkDocumentMapping(ctx context.Context, value any, limits Limits, domain string) error {
	if fitsDocumentMetrics(ctx, value, limits) {
		return nil
	}
	encoded, err := EncodeValue(value)
	if err != nil {
		return err
	}
	return checkResourceValue(encoded, limits, domain)
}

// --- document_normalization.go ---

func normalizeDocumentMapping[T any](ctx context.Context, input T, limits Limits) T {
	owner, _ := ctx.Value(documentMetricsKey{}).(*documentMetrics)
	switch typed := any(input).(type) {
	case *Request:
		if typed == nil {
			return input
		}
		owned := cloneCoreRequestPointer(typed)
		if owner != nil {
			owner.mu.Lock()
			cache := semanticCache{limits: limits, normalizationFacts: &owner.cache}
			normalizeCoreRequestPointer(&owned, &cache)
			owner.mergeFactsCacheLocked(&cache)
			owner.mu.Unlock()
		} else {
			cache := semanticCache{limits: limits}
			normalizeCoreRequestPointer(&owned, &cache)
		}
		return any(owned).(T)
	case *Response:
		if typed == nil {
			return input
		}
		owned := cloneCoreResponsePointer(typed)
		if owner != nil {
			owner.mu.Lock()
			cache := semanticCache{limits: limits, normalizationFacts: &owner.cache}
			normalizeCoreResponsePointer(&owned, &cache)
			owner.mergeFactsCacheLocked(&cache)
			owner.mu.Unlock()
		} else {
			cache := semanticCache{limits: limits}
			normalizeCoreResponsePointer(&owned, &cache)
		}
		return any(owned).(T)
	}
	if owner == nil {
		return normalizeMappingSemantic(input, limits)
	}
	value := reflect.ValueOf(input)
	plan := typedLimitPlans[value.Type()]
	owned := cloneSemantic(value, plan)
	owner.mu.Lock()
	defer owner.mu.Unlock()
	cache := semanticCache{limits: limits, normalizationFacts: &owner.cache}
	cache.normalizeDocument(owned, plan)
	return owned.Interface().(T)
}

// --- document_sort.go ---

type documentSortKey struct {
	text   string
	number *big.Rat
	isText bool
	decode error
}

func decodeDocumentSortKey(output JSONOutput) documentSortKey {
	var key documentSortKey
	switch plannedJSONType(output) {
	case "string":
		key.isText = true
		key.decode = output.value.Decode(&key.text)
	case "number":
		key.number, _ = exactNumber(strings.TrimSpace(output.value.raw))
	}
	return key
}

func compareDocumentSortKeys(left, right documentSortKey) (int, error) {
	if left.decode != nil {
		return 0, left.decode
	}
	if right.decode != nil {
		return 0, right.decode
	}
	if left.isText && right.isText {
		return strings.Compare(left.text, right.text), nil
	}
	if left.number != nil && right.number != nil {
		return left.number.Cmp(right.number), nil
	}
	return 0, fmt.Errorf("sort keys must have matching string or number types")
}

// --- field_observation.go ---

type ProtocolObservedField struct {
	Direction Direction `json:"direction"`
	Path      string    `json:"path"`
}

// ProtocolFieldObservation relates dispatch, provider and core values without
// retaining their enclosing documents or inferring a protocol family.
type ProtocolFieldObservation struct {
	Transport Transport             `json:"transport"`
	Request   ProtocolObservedField `json:"request"`
	Response  ProtocolObservedField `json:"response"`
	Core      ProtocolObservedField `json:"core"`
	Output    ProtocolObservedField `json:"output"`
}

type compiledFieldObservation struct {
	declaration                     ProtocolFieldObservation
	request, response, core, output []string
}

type observedField struct {
	Present bool  `json:"present"`
	Value   Value `json:"value,omitzero"`
}

type fieldObservation struct {
	Request    observedField `json:"request"`
	Response   observedField `json:"response"`
	source     Identity
	target     Identity
	definition compiledFieldObservation
	output     []string
	outputPath string
}

func (compiled *Compiled) compileFieldObservations(declarations map[string]ProtocolFieldObservation) error {
	if len(declarations) > compiled.limits.StateItems {
		return fmt.Errorf("/mapping/fieldObservations: exceeds state item limit")
	}
	if len(declarations) == 0 {
		return nil
	}
	compiled.packagePlan.fieldObservations = make(map[string]compiledFieldObservation, len(declarations))
	for name, declaration := range declarations {
		path := "/mapping/fieldObservations/" + escapePointer(name)
		if !definitionIdentifier.MatchString(name) || declaration.Transport != HTTPJSON || declaration.Request.Direction != EncodeRequest || declaration.Response.Direction != DecodeResponse || declaration.Core.Direction != DecodeResponse || declaration.Output.Direction != EncodeResponse {
			return fmt.Errorf("%s: requires declared HTTP request/response directions", path)
		}
		plan := compiledFieldObservation{declaration: declaration}
		for _, field := range []struct {
			definition ProtocolObservedField
			pointer    *[]string
		}{
			{declaration.Request, &plan.request}, {declaration.Response, &plan.response}, {declaration.Core, &plan.core}, {declaration.Output, &plan.output},
		} {
			if _, exists := compiled.mappings[field.definition.Direction]; !exists {
				return fmt.Errorf("%s: observed direction is not implemented", path)
			}
			pointer, err := parsePointer(field.definition.Path)
			if err != nil || len(pointer) == 0 {
				return fmt.Errorf("%s: observation requires a non-root field pointer", path)
			}
			*field.pointer = pointer
		}
		if !isObservedCoreField(plan.core) {
			return fmt.Errorf("%s/core: field is not declared by the core response", path)
		}
		compiled.packagePlan.fieldObservations[name] = plan
	}
	return nil
}

func isObservedCoreField(pointer []string) bool {
	if len(pointer) != 1 {
		return false
	}
	root := reflect.TypeFor[Response]()
	for index := range root.NumField() {
		field := root.Field(index)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == pointer[0] {
			return field.Type == reflect.TypeFor[Value]()
		}
	}
	return false
}

func (route ConversionContext) observeRequestFields(ingress, upstream *Compiled, outbound Value) (ConversionContext, error) {
	if route.Transport != HTTPJSON || ingress == nil || upstream == nil {
		return route, nil
	}
	reader := newNativeComparisonReader(outbound)
	for name, source := range upstream.packagePlan.fieldObservations {
		target, exists := ingress.packagePlan.fieldObservations[name]
		if !exists || source.declaration.Core != target.declaration.Core || source.declaration.Transport != route.Transport {
			continue
		}
		value, err := readValuePointerWithin(outbound, source.request, reader)
		if err != nil {
			return route, err
		}
		if route.fieldObservations == nil {
			route.fieldObservations = make(map[string]fieldObservation)
		}
		route.fieldObservations[name] = fieldObservation{Request: observeField(value), source: upstream.identity, target: ingress.identity,
			definition: source, output: target.output, outputPath: target.declaration.Output.Path}
	}
	return route, nil
}

func hasFieldObservationPair(ingress, upstream *Compiled) bool {
	if ingress == nil || upstream == nil {
		return false
	}
	for name, source := range upstream.packagePlan.fieldObservations {
		if target, exists := ingress.packagePlan.fieldObservations[name]; exists && source.declaration.Core == target.declaration.Core {
			return true
		}
	}
	return false
}

func observeField(value Value) observedField {
	return observedField{Present: !value.IsZero(), Value: Value{raw: strings.Clone(value.raw)}}
}

func (route ConversionContext) observeResponseFields(body []byte) (ConversionContext, error) {
	if len(route.fieldObservations) == 0 {
		return route, nil
	}
	value, err := ParseValue(body)
	if err != nil {
		return route, err
	}
	return route.observeResponseValue(value)
}

func (route ConversionContext) observeResponseValue(value Value) (ConversionContext, error) {
	if len(route.fieldObservations) == 0 {
		return route, nil
	}
	reader := newNativeComparisonReader(value)
	observations := make(map[string]fieldObservation, len(route.fieldObservations))
	for name, observation := range route.fieldObservations {
		selected, err := readValuePointerWithin(value, observation.definition.response, reader)
		if err != nil {
			return route, err
		}
		observation.Response = observeField(selected)
		observations[name] = observation
	}
	route.fieldObservations = observations
	return route, nil
}

func (route ConversionContext) attributeObservedFieldFailure(err error, response *Response, wire Value) error {
	if response == nil {
		return err
	}
	return route.attributeObservedFieldReader(err, func(pointer []string) (JSONOutput, error) {
		return readCoreResponseOutput(response, pointer, nil)
	}, wire)
}

func (route ConversionContext) attributeObservedFieldReader(err error, read func([]string) (JSONOutput, error), wire Value) error {
	var failure *ConversionError
	if read == nil || len(route.fieldObservations) == 0 || !errors.As(err, &failure) {
		return err
	}
	var issues []ConversionIssue
	for _, observation := range route.fieldObservations {
		if observation.source != route.Source || observation.target != route.Target {
			continue
		}
		core, readErr := read(observation.definition.core)
		if readErr != nil || core.node != nil || core.value != observation.Response.Value {
			continue
		}
		value, readErr := readValuePointer(wire, observation.output)
		if readErr != nil || !value.IsZero() != observation.Response.Present || value != observation.Response.Value {
			continue
		}
		for index, issue := range failure.Issues {
			if issue.Path != observation.outputPath || issue.Direction != EncodeResponse || issue.Code != ConversionRejected {
				continue
			}
			if issues == nil {
				issues = append([]ConversionIssue(nil), failure.Issues...)
			}
			issues[index].Code, issues[index].Protocol, issues[index].Direction = UpstreamContractViolation, route.Source, DecodeResponse
			issues[index].Stage, issues[index].Path = "decode.response", observation.definition.declaration.Response.Path
		}
	}
	if issues == nil {
		return err
	}
	return &ConversionError{Cause: err, Issues: issues}
}

// --- json_output.go ---

const jsonOutputPartCapacity = 64

// JSONOutput is an immutable, closed JSON construction plan. Containers snapshot
// their input maps/slices; leaves are already validated immutable Values. Nested
// containers do not encode intermediate documents or expose placeholder Values.
// The zero value means absent, not null. Runtime callers retain their normal
// semantic, mapping and final-wire budgets around Encode.
type JSONOutput struct {
	value        Value
	node         *jsonOutputNode
	rawOrigin    documentRawOrigin
	leafFacts    *documentLeafFacts
	embeddedRoot bool
}

type jsonOutputNode struct {
	object           bool
	wasJSONLeaf      bool
	origin           coreOriginTag
	hasCanonicalKeys bool
	hasSortedFields  bool
	encodedBytes     int
	fields           []jsonOutputField
	items            []JSONOutput
}

func (node *jsonOutputNode) directFields() []jsonOutputField   { return node.fields }
func (node *jsonOutputNode) fieldCount() int                   { return len(node.fields) }
func (node *jsonOutputNode) fieldAt(index int) jsonOutputField { return node.fields[index] }
func (node *jsonOutputNode) directItems() []JSONOutput         { return node.items }
func (node *jsonOutputNode) itemCount() int                    { return len(node.items) }
func (node *jsonOutputNode) itemAt(index int) JSONOutput       { return node.items[index] }
func (node *jsonOutputNode) appendDirectField(field jsonOutputField) {
	node.fields = append(node.fields, field)
}
func (node *jsonOutputNode) appendDirectItem(item JSONOutput) { node.items = append(node.items, item) }

type documentRawOrigin uint8

const (
	documentRawUnknown documentRawOrigin = iota
	documentRawRead
	documentRawLiteral
	documentRawParsed
)

func (output JSONOutput) withRawOrigin(origin documentRawOrigin) JSONOutput {
	if output.node == nil && output.rawOrigin == documentRawUnknown && (output.value.IsObject() || output.value.IsArray()) {
		output.rawOrigin = origin
	}
	return output
}

type jsonOutputField struct {
	key   string
	value JSONOutput
}

// JSONLeaf shares immutable storage. A direct root leaf retains its exact wire
// spelling; enclosing containers apply the same compaction/escaping as EncodeValue.
func JSONLeaf(value Value) JSONOutput { return JSONOutput{value: value} }

// JSONObject snapshots fields in the same sorted-key order as EncodeValue.
// Absent entries are invalid; adapters that omit optional fields remove them first.
func JSONObject(fields map[string]JSONOutput) JSONOutput {
	if fields == nil {
		return JSONLeaf(Value{raw: "null"})
	}
	node := &jsonOutputNode{object: true, hasCanonicalKeys: true, hasSortedFields: true, fields: make([]jsonOutputField, 0, len(fields))}
	for _, key := range sortedKeys(fields) {
		node.hasCanonicalKeys = node.hasCanonicalKeys && utf8.ValidString(key)
		node.fields = append(node.fields, jsonOutputField{key, fields[key]})
	}
	return JSONOutput{node: node}
}

// JSONArray snapshots items. A nil slice is null; a non-nil empty slice is [].
func JSONArray(items []JSONOutput) JSONOutput {
	if items == nil {
		return JSONLeaf(Value{raw: "null"})
	}
	return JSONOutput{node: &jsonOutputNode{items: append([]JSONOutput{}, items...)}}
}

func (output JSONOutput) IsZero() bool { return output.node == nil && output.value.IsZero() }

// Encode resolves raw leaf normalization once, computes the exact output size,
// then writes one owned result. No payload-sized intermediate container strings
// are built. Plans contain no public mutable nodes and cannot form cycles.
func (output JSONOutput) Encode(ctx context.Context) (Value, error) {
	return output.encodeWithin(ctx, nil)
}

func (output JSONOutput) encodeWithin(ctx context.Context, cache *semanticCache) (Value, error) {
	if output.node == nil {
		if err := ctx.Err(); err != nil {
			return Value{}, err
		}
		if output.value.IsZero() {
			return Value{}, fmt.Errorf("absent JSON value requires omission")
		}
		if output.embeddedRoot {
			return cache.normalize(output.value), nil
		}
		return output.value, nil
	}
	parts := jsonOutputParts{cache: cache}
	if err := parts.prepare(ctx, output); err != nil {
		return Value{}, err
	}
	return parts.encode(ctx)
}

// equalJSONOutputBytes compares complete encoded roots. Byte equality does not
// establish provenance or authorize native replay.
func equalJSONOutputBytes(ctx context.Context, left, right JSONOutput) (bool, error) {
	var leftParts, rightParts jsonOutputParts
	if err := leftParts.prepare(ctx, left); err != nil {
		return false, err
	}
	if err := rightParts.prepare(ctx, right); err != nil {
		return false, err
	}
	return leftParts.equalBytes(ctx, &rightParts)
}

func equalEmbeddedDocumentBytes(ctx context.Context, left, right JSONOutput) (bool, error) {
	leftCompact, rightCompact := left.node != nil || left.embeddedRoot, right.node != nil || right.embeddedRoot
	if !leftCompact && !rightCompact {
		return equalJSONOutputBytes(ctx, left, right)
	}
	leftParts := jsonOutputParts{comparisonSpans: leftCompact}
	rightParts := jsonOutputParts{comparisonSpans: rightCompact}
	if err := leftParts.prepare(ctx, left); err != nil {
		return false, err
	}
	if err := rightParts.prepare(ctx, right); err != nil {
		return false, err
	}
	leftCursor, rightCursor := compactDocumentCursor{parts: &leftParts, exact: !leftCompact}, compactDocumentCursor{parts: &rightParts, exact: !rightCompact}
	for offset := 0; ; offset++ {
		if offset%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		leftByte, leftMore := leftCursor.next()
		rightByte, rightMore := rightCursor.next()
		if leftMore != rightMore || leftByte != rightByte {
			return false, ctx.Err()
		}
		if !leftMore {
			return true, ctx.Err()
		}
	}
}

type compactDocumentCursor struct {
	parts   *jsonOutputParts
	part    int
	raw     string
	escape  string
	quoted  bool
	escaped bool
	exact   bool
}

func (cursor *compactDocumentCursor) next() (byte, bool) {
	if len(cursor.escape) != 0 {
		result := cursor.escape[0]
		cursor.escape = cursor.escape[1:]
		return result, true
	}
	for {
		if len(cursor.raw) == 0 {
			if cursor.part == cursor.parts.count {
				return 0, false
			}
			cursor.raw = cursor.parts.readPart(cursor.part)
			cursor.part++
			if len(cursor.raw) == 0 {
				continue
			}
		}
		result := cursor.raw[0]
		cursor.raw = cursor.raw[1:]
		if cursor.exact {
			return result, true
		}
		if cursor.escaped {
			cursor.escaped = false
			return result, true
		}
		switch result {
		case ' ', '\t', '\r', '\n':
			if !cursor.quoted {
				continue
			}
		case '"':
			cursor.quoted = !cursor.quoted
		case '\\':
			cursor.escaped = cursor.quoted
		case '<':
			cursor.escape = `u003c`
		case '>':
			cursor.escape = `u003e`
		case '&':
			cursor.escape = `u0026`
		case '\xe2':
			if strings.HasPrefix(cursor.raw, "\x80\xa8") {
				cursor.raw, cursor.escape = cursor.raw[2:], `u2028`
			} else if strings.HasPrefix(cursor.raw, "\x80\xa9") {
				cursor.raw, cursor.escape = cursor.raw[2:], `u2029`
			}
		}
		if cursor.escape != "" {
			return '\\', true
		}
		return result, true
	}
}

type jsonOutputParts struct {
	parts           [jsonOutputPartCapacity]string
	overflow        []string
	count           int
	nativeFields    []nativeWireField
	bytes           int
	cache           *semanticCache
	meter           *valueTokenMeter
	meterErr        error
	forward         *wireForwardCheck
	matching        string
	matchEnd        int
	emitted         immutableSpan
	countOnly       bool
	comparisonSpans bool
	sink            func(string) error
	writer          *vmWireWriter
	writerLimit     int
	frameStable     bool
	trace           *MaterializationTrace
	region          EngineRegion
}

// prepare borrows exact root spelling; only leaves embedded in containers are
// compacted. Parts are local to the operation that encodes or compares them.
func (parts *jsonOutputParts) prepare(ctx context.Context, output JSONOutput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if output.node == nil {
		if output.value.IsZero() {
			return fmt.Errorf("absent JSON value requires omission")
		}
		if parts.comparisonSpans {
			return parts.addComparisonSpan(output)
		}
		if output.embeddedRoot {
			return parts.add(parts.cache.normalize(output.value).raw)
		}
		return parts.add(output.value.raw)
	}
	return parts.collect(ctx, output)
}

func (parts *jsonOutputParts) encode(ctx context.Context) (Value, error) {
	var builder strings.Builder
	builder.Grow(parts.bytes)
	for index := range parts.count {
		if err := ctx.Err(); err != nil {
			return Value{}, err
		}
		builder.WriteString(parts.readPart(index))
	}
	if err := ctx.Err(); err != nil {
		return Value{}, err
	}
	value := Value{raw: builder.String()}
	parts.emitted = spanIdentity(value.raw)
	return value, nil
}

func (parts *jsonOutputParts) noteCopy(bytes int) {
	if parts.trace != nil {
	}
}

func (parts *jsonOutputParts) equalBytes(ctx context.Context, other *jsonOutputParts) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if parts.bytes != other.bytes {
		return false, nil
	}
	leftIndex, rightIndex := 0, 0
	leftOffset, rightOffset := 0, 0
	for leftIndex < parts.count && rightIndex < other.count {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		leftPart, rightPart := parts.readPart(leftIndex), other.readPart(rightIndex)
		left, right := leftPart[leftOffset:], rightPart[rightOffset:]
		length := min(len(left), len(right))
		if left[:length] != right[:length] {
			return false, ctx.Err()
		}
		leftOffset += length
		rightOffset += length
		if leftOffset == len(leftPart) {
			leftIndex++
			leftOffset = 0
		}
		if rightOffset == len(rightPart) {
			rightIndex++
			rightOffset = 0
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}

func (parts *jsonOutputParts) add(raw string) error {
	if len(raw) > int(^uint(0)>>1)-parts.bytes {
		return fmt.Errorf("JSON output exceeds integer capacity")
	}
	if parts.matching != "" && parts.matchEnd >= 0 {
		if strings.HasPrefix(parts.matching[parts.matchEnd:], raw) {
			parts.matchEnd += len(raw)
		} else {
			parts.matchEnd = -1
		}
	}
	parts.bytes += len(raw)
	if parts.writer != nil {
		if parts.writerLimit == 0 || parts.bytes <= parts.writerLimit {
			parts.writer.write(raw)
		}
		return nil
	}
	if parts.sink != nil {
		return parts.sink(raw)
	}
	if parts.countOnly {
		return nil
	}
	if parts.count < len(parts.parts) {
		parts.parts[parts.count] = raw
	} else {
		if parts.count == len(parts.parts) {
			parts.overflow = make([]string, 0, jsonOutputPartCapacity)
		}
		parts.overflow = append(parts.overflow, raw)
	}
	parts.count++
	return nil
}

func (parts *jsonOutputParts) readPart(index int) string {
	if index < len(parts.parts) {
		return parts.parts[index]
	}
	return parts.overflow[index-len(parts.parts)]
}

func (parts *jsonOutputParts) matches(raw string) bool {
	if len(raw) != parts.bytes {
		return false
	}
	if parts.matching != "" && spanIdentity(parts.matching) == spanIdentity(raw) {
		return parts.matchEnd == len(raw)
	}
	for index := range parts.count {
		part := parts.readPart(index)
		if !strings.HasPrefix(raw, part) {
			return false
		}
		raw = raw[len(part):]
	}
	return true
}

func (parts *jsonOutputParts) meterToken(depthChange int) {
	if parts.meter != nil && parts.meterErr == nil {
		parts.meterErr = parts.meter.consume(depthChange)
	}
}

func (parts *jsonOutputParts) collect(ctx context.Context, output JSONOutput) error {
	return parts.collectSchema(ctx, output, nil)
}

func (parts *jsonOutputParts) addComparisonSpan(output JSONOutput) error {
	raw := output.value.raw
	if output.leafFacts != nil && output.leafFacts.codecBytes || output.leafFacts == nil && !utf8.ValidString(raw) {
		raw = compactValueString(raw)
	}
	return parts.add(raw)
}

func (parts *jsonOutputParts) collectSchema(ctx context.Context, output JSONOutput, schema *wireSchemaPlan) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if output.node == nil {
		if output.value.IsZero() {
			return fmt.Errorf("absent JSON value requires omission")
		}
		if parts.comparisonSpans {
			return parts.addComparisonSpan(output)
		}
		raw, stable := parts.cache.normalizeObserved(output.value, parts.trace, parts.region)
		parts.frameStable = parts.frameStable && stable
		parts.checkSpan(raw, schema)
		return parts.add(raw)
	}
	node := output.node
	open, close := "[", "]"
	kind := ArrayType
	if node.object {
		open, close = "{", "}"
		kind = ObjectType
		if !node.hasCanonicalKeys && parts.forward != nil {
			parts.forward.valid = false
		}
	}
	object := parts.forward.container(schema, kind)
	captureFields := parts.count == 0 && parts.nativeFields != nil && node.object
	if err := parts.add(open); err != nil {
		return err
	}
	parts.meterToken(1)
	count := node.itemCount()
	if node.object {
		count = node.fieldCount()
	}
	written := 0
	for index := range count {
		if written > 0 {
			if err := parts.add(","); err != nil {
				return err
			}
		}
		written++
		var child JSONOutput
		var childSchema *wireSchemaPlan
		var fieldKey string
		if node.object {
			field := node.fieldAt(index)
			fieldKey = field.key
			childSchema = parts.forward.member(&object, field.key)
			parts.meterToken(0)
			if jsonStringBytes(field.key) == len(field.key)+2 {
				if err := parts.add(`"`); err != nil {
					return err
				}
				if err := parts.add(field.key); err != nil {
					return err
				}
				if err := parts.add(`":`); err != nil {
					return err
				}
			} else {
				key := StringValue(field.key).raw
				if parts.frameStable {
					parts.frameStable = wireSpanStringUnchanged(key)
				}
				if err := parts.add(key + ":"); err != nil {
					return err
				}
			}
			child = field.value
		} else {
			child = node.itemAt(index)
			if schema != nil {
				childSchema = schema.items
			}
		}
		first := parts.count
		if err := parts.collectSchema(ctx, child, childSchema); err != nil {
			return err
		}
		if captureFields {
			parts.rememberNativeField(fieldKey, first)
		}
	}
	if node.object {
		parts.forward.closeObject(object)
	}
	parts.meterToken(-1)
	return parts.add(close)
}

// --- materialization_trace.go ---

type materializationTraceKey struct{}

// MaterializationTrace records typed document execution counts for one
// explicitly observed request. It does not affect routing.
type MaterializationTrace struct {
	mu          sync.Mutex
	counts      map[Direction]int
	expressions map[Direction]DocumentExpressionCounts
}

func ObserveMaterialization(ctx context.Context) (context.Context, *MaterializationTrace) {
	trace := &MaterializationTrace{
		counts:      make(map[Direction]int),
		expressions: make(map[Direction]DocumentExpressionCounts),
	}
	return context.WithValue(ctx, materializationTraceKey{}, trace), trace
}

type EngineRegion struct {
	Direction Direction
	Stage     string
}

type DocumentExpressionCounts struct {
	Instructions int
	LegacyNodes  int
}

func (trace *MaterializationTrace) DocumentExpressions() map[Direction]DocumentExpressionCounts {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return maps.Clone(trace.expressions)
}

func (trace *MaterializationTrace) noteExpression(direction Direction, lowered bool) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	count := trace.expressions[direction]
	if lowered {
		count.Instructions++
	} else {
		count.LegacyNodes++
	}
	trace.expressions[direction] = count
}

func (trace *MaterializationTrace) Counts() map[Direction]int {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return maps.Clone(trace.counts)
}

func noteMaterialization(ctx context.Context, direction Direction) {
	if trace, ok := ctx.Value(materializationTraceKey{}).(*MaterializationTrace); ok {
		trace.mu.Lock()
		trace.counts[direction]++
		trace.mu.Unlock()
	}
}

// --- object_field_view.go ---

const (
	objectFieldSmallCapacity  = 4
	objectFieldInlineCapacity = 8
)

// Views are immutable after publication and live within their input owner.
type objectFieldView struct {
	fields []objectField
	mapped Object
}

type smallObjectFieldView struct {
	objectFieldView
	storage [objectFieldSmallCapacity]objectField
}

type mediumObjectFieldView struct {
	objectFieldView
	storage [objectFieldInlineCapacity]objectField
}

type objectFieldBuilder struct {
	fields [objectFieldInlineCapacity]objectField
	count  int
	mapped Object
}

func (value Value) readObjectView(reader *valueReader) (*objectFieldView, error) {
	var builder objectFieldBuilder
	if _, err := value.scanObjectFields(reader, &builder); err != nil {
		return nil, err
	}
	return builder.finish(), nil
}

func (builder *objectFieldBuilder) finishInto(dst *mediumObjectFieldView) *objectFieldView {
	if dst != nil && builder.mapped == nil {
		if builder.count == 0 {
			dst.fields = nil
			dst.mapped = nil
			return &dst.objectFieldView
		}
		if builder.count <= objectFieldInlineCapacity {
			copy(dst.storage[:builder.count], builder.fields[:builder.count])
			dst.fields = dst.storage[:builder.count]
			dst.mapped = nil
			return &dst.objectFieldView
		}
	}
	return builder.finish()
}

func (value Value) readOutputFields(keys []string, isInclude bool) ([]jsonOutputField, error) {
	var builder objectFieldBuilder
	if _, err := value.scanObjectFields(&valueReader{}, &builder); err != nil {
		return nil, err
	}
	return builder.buildOutputFields(keys, isInclude), nil
}

// Selected keys own storage independently of the scanned input. Member values
// keep the existing immutable-leaf ownership after selection and normalization.
func (builder *objectFieldBuilder) buildOutputFields(keys []string, isInclude bool) []jsonOutputField {
	return builder.selectOutputFields(keys, isInclude, false)
}

func (builder *objectFieldBuilder) selectOutputFields(keys []string, isInclude, deferValues bool) []jsonOutputField {
	capacity := builder.count
	if builder.mapped != nil {
		capacity = len(builder.mapped)
	}
	if isInclude {
		capacity = min(capacity, len(keys))
	}
	selected := make([]jsonOutputField, 0, capacity)
	appendField := func(key string, value Value) {
		_, isSelected := slices.BinarySearch(keys, key)
		if isSelected != isInclude {
			return
		}
		output := JSONLeaf(value)
		if deferValues {
			output.embeddedRoot = true
		} else {
			key = strings.Clone(key)
			output.value.raw = compactValueString(value.raw)
		}
		selected = append(selected, jsonOutputField{key, output})
	}
	if builder.mapped != nil {
		for key, value := range builder.mapped {
			appendField(key, value)
		}
	} else {
		for _, field := range builder.fields[:builder.count] {
			appendField(field.key, field.value)
		}
	}
	slices.SortFunc(selected, func(left, right jsonOutputField) int { return cmp.Compare(left.key, right.key) })
	return selected
}

func (builder *objectFieldBuilder) addField(field objectField) {
	if builder.mapped != nil {
		builder.mapped[field.key] = field.value
		return
	}
	for index := range builder.count {
		if builder.fields[index].key == field.key {
			builder.fields[index].value = field.value
			return
		}
	}
	if builder.count < len(builder.fields) {
		builder.fields[builder.count] = field
		builder.count++
		return
	}
	builder.mapped = make(Object, objectFieldInlineCapacity+1)
	for _, previous := range builder.fields {
		builder.mapped[previous.key] = previous.value
	}
	builder.mapped[field.key] = field.value
}

func (builder *objectFieldBuilder) finish() *objectFieldView {
	if builder.mapped != nil || builder.count == 0 {
		return &objectFieldView{mapped: builder.mapped}
	}
	var view *objectFieldView
	if builder.count <= objectFieldSmallCapacity {
		storage := &smallObjectFieldView{}
		storage.fields = storage.storage[:builder.count]
		view = &storage.objectFieldView
	} else {
		storage := &mediumObjectFieldView{}
		storage.fields = storage.storage[:builder.count]
		view = &storage.objectFieldView
	}
	copy(view.fields, builder.fields[:builder.count])
	return view
}

func (view *objectFieldView) readMember(key string) (Value, bool) {
	if view.mapped != nil {
		value, exists := view.mapped[key]
		return value, exists
	}
	for _, field := range view.fields {
		if field.key == key {
			return field.value, true
		}
	}
	return Value{}, false
}

// --- output_constraint.go ---

const (
	outputConstraintPath    = "/parameters/outputConstraint"
	outputConstraintVersion = 1
)

// The core owns intent shape. Each target Mapping owns schema expressibility.
func validateOutputConstraint(value Value) error {
	if value.IsZero() {
		return nil
	}
	fields, err := value.readObjectWithin(&scalarInputReader)
	if err != nil {
		return streamIssue(InvalidInput, outputConstraintPath, "output constraint must be an object")
	}
	allowed := []string{"version", "kind", "enforcement", "dialect", "schema", "name", "description"}
	for _, name := range sortedKeys(fields) {
		if !slices.Contains(allowed, name) {
			return streamIssue(InvalidInput, outputConstraintPath+"/"+escapePointer(name), "unknown output constraint member")
		}
	}
	var version int
	if fields["version"].Decode(&version) != nil || version != outputConstraintVersion {
		return streamIssue(InvalidInput, outputConstraintPath+"/version", "output constraint version must be 1")
	}
	kind := fields["kind"]
	if !kind.IsString("text") && !kind.IsString("json") && !kind.IsString("json-object") && !kind.IsString("json-schema") {
		return streamIssue(InvalidInput, outputConstraintPath+"/kind", "output constraint kind must be text, json, json-object or json-schema")
	}
	enforcement := fields["enforcement"]
	if !enforcement.IsString("required") && !enforcement.IsString("preferred") {
		return streamIssue(InvalidInput, outputConstraintPath+"/enforcement", "output constraint enforcement must be required or preferred")
	}
	if !kind.IsString("json-schema") {
		for _, name := range []string{"dialect", "schema", "name", "description"} {
			if !fields[name].IsZero() {
				return streamIssue(InvalidInput, outputConstraintPath+"/"+name, "this member requires a JSON Schema output constraint")
			}
		}
		if !enforcement.IsString("required") {
			return streamIssue(InvalidInput, outputConstraintPath+"/enforcement", "text and JSON-only formats require an explicit output contract")
		}
		return nil
	}
	if !fields["dialect"].IsString("json-schema") {
		return streamIssue(InvalidInput, outputConstraintPath+"/dialect", "output constraint dialect must be json-schema")
	}
	if !fields["schema"].IsObject() {
		return streamIssue(InvalidInput, outputConstraintPath+"/schema", "output constraint schema must be an object")
	}
	for _, name := range []string{"name", "description"} {
		if !fields[name].IsZero() && jsonValueKind(fields[name]) != "string" {
			return streamIssue(InvalidInput, outputConstraintPath+"/"+name, "output constraint hint must be a string")
		}
	}
	return nil
}

// --- output_stream.go ---

func (options EvaluationContext) WithOutputStream(validation *WireStreamValidation) EvaluationContext {
	options.outputStream = validation
	return options
}

// CommitDelivery records successful delivery of the last accepted output batch.
// The single owner calls it only after all writes and their Flush succeed, or
// after explicitly simulating successful delivery during offline verification.
// It does not check cancellation: a successful Flush has already happened.
func (validation *WireStreamValidation) CommitDelivery() error {
	if validation == nil || validation.direction != EncodeEvent || validation.packageStream == nil {
		return fmt.Errorf("delivery commit requires an output package stream")
	}
	state := validation.packageStream
	if budget := state.retention.budget; budget != nil {
		if err := budget.Check(); err != nil {
			return err
		}
	}
	if !state.hasPendingDelivery {
		return fmt.Errorf("delivery commit requires a successfully accepted output frame")
	}
	if validation.deliveryRanges != nil {
		if err := validation.deliveryRanges.commit(); err != nil {
			return err
		}
		state.rangeBytes = validation.deliveryRanges.bytes
		state.retention.commit(state.retainedItems(), state.retainedBytes())
	}
	state.delivered = state.accepted
	state.deliveredFrameNumber = state.frameNumber
	state.hasPendingDelivery = false
	return nil
}

// AbortDelivery closes this output after an uncertain Write or Flush. Previously
// committed positions remain facts; the staged batch can never be committed or
// resumed. The host keeps the original transport error as the failure cause.
func (validation *WireStreamValidation) AbortDelivery() {
	validation.deliveryAborted = true
	if ranges := validation.deliveryRanges; ranges != nil {
		*ranges = deliveryRangeStream{}
	}
	if state := validation.packageStream; state != nil {
		// An aborted stream can expose its committed position for diagnostics,
		// but cannot resume. Entity payloads, aliases and intervals have no owner.
		*state = packageStreamValidation{retention: state.retention, contract: state.contract, target: state.target, direction: state.direction, limits: state.limits,
			accepted: state.delivered, delivered: state.delivered, frameNumber: state.frameNumber, deliveredFrameNumber: state.deliveredFrameNumber,
			identityBytes: len(state.delivered.responseID), hasRejectedFrame: true}
		state.retention.commit(state.retainedItems(), state.retainedBytes())
	}
}

// Release drops request-owned validation state when delivery or cancellation
// settles. A released validator remains closed and cannot resume an output.
func (validation *WireStreamValidation) Release() {
	validation.AbortDelivery()
	if state := validation.packageStream; state != nil {
		state.retention.release()
	}
	validation.deliveryRanges = nil
	validation.packageStream = nil
}

func (runtime evaluationRuntime) readOutputStream(field string) (plannedOutput, error) {
	if runtime.outputStream == nil {
		return plannedOutput{}, fmt.Errorf("output stream metadata is not bound to this mapping and scope")
	}
	if runtime.outputStream.hasRejectedFrame {
		return plannedOutput{}, operationMetadataError("/delivery", "rejected output cannot resume from a delivery position")
	}
	position := runtime.outputStream.delivered
	switch field {
	case "responseId":
		if !position.hasStarted {
			return plannedOutput{}, nil
		}
		return plannedLeaf(StringValue(position.responseID)), nil
	case "sequence":
		if !position.hasSequence {
			return plannedOutput{}, nil
		}
		return plannedLeaf(coreInteger(position.sequence)), nil
	case "started":
		return plannedLeaf(coreBoolean(position.hasStarted)), nil
	case "terminal":
		return plannedLeaf(coreBoolean(position.isTerminal)), nil
	}
	panic("uncompiled output stream field")
}
