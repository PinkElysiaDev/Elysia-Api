package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/protocol/wire"
)

// --- semantic_cache.go ---

const semanticCacheMinBytes = 256

type semanticMetrics struct{ bytes, nodes, depth int }

type semanticValueEntry struct {
	metrics              semanticMetrics
	hasMetrics           bool
	normalized           Value
	hasNormalized        bool
	stable               bool
	hasVerifiedForward   bool
	verifiedSchema       *wireSchemaPlan
	verifiedForwardSteps uint
}

// semanticCache retains immutable values only within one execution segment.
// Reuse saves scans, never occurrences: each reference contributes its full
// encoded size and node count at its actual nesting depth.
type semanticCache struct {
	// normalizationFacts is borrowed only while its document owner is locked.
	normalizationFacts *semanticCache
	limits             Limits
	entries            map[immutableSpan]semanticValueEntry
	inline             *[2]semanticCacheEntry
	inlineCount        int
	retainedBytes      int
}

type semanticCacheEntry struct {
	value immutableSpan
	entry semanticValueEntry
}

// Most frame-local segments visit only a payload and its native envelope. A
// lazily allocated two-entry workspace avoids a hash table (and hashing large
// identical strings) without increasing storage for executions that cache none.
// Wider segments use storage identities instead of hashing entire payloads;
// independently allocated equal content may miss. No storage crosses requests.
func (cache *semanticCache) lookup(value Value) (semanticValueEntry, bool) {
	identity := spanIdentity(value.raw)
	for index := range cache.inlineCount {
		if cached := cache.inline[index]; cached.value == identity {
			return cached.entry, true
		}
	}
	entry, exists := cache.entries[identity]
	return entry, exists
}

func (cache *semanticCache) size() int { return cache.inlineCount + len(cache.entries) }

func (cache *semanticCache) check(value any, limits Limits) error {
	if cache == nil {
		return checkSemanticValue(value, limits)
	}
	meter := typedMeter{limits: limits, cache: cache}
	if meter.visitSemantic(value) && meter.fits() {
		return nil
	}
	// Preserve exact observed counts and the encoder's original error priority.
	return checkSemanticValue(value, limits)
}

func (entry semanticValueEntry) retainedBytes(value Value) int {
	size := len(value.raw)
	if entry.hasNormalized && entry.normalized != value {
		size += len(entry.normalized.raw)
	}
	return size
}

func (cache *semanticCache) store(value Value, entry semanticValueEntry) {
	identity := spanIdentity(value.raw)
	previous, exists := cache.lookup(value)
	if !exists && cache.size() >= cache.limits.StateItems {
		return
	}
	previousBytes := 0
	if exists {
		previousBytes = previous.retainedBytes(value)
	}
	remaining := cache.limits.BufferBytes - (cache.retainedBytes - previousBytes)
	if len(value.raw) > remaining {
		return
	}
	if entry.hasNormalized && entry.normalized != value && len(entry.normalized.raw) > remaining-len(value.raw) {
		return
	}
	for index := range cache.inlineCount {
		if cache.inline[index].value == identity {
			cache.inline[index].entry = entry
			cache.retainedBytes += entry.retainedBytes(value) - previousBytes
			return
		}
	}
	if !exists && cache.inlineCount < 2 {
		if cache.inline == nil {
			cache.inline = new([2]semanticCacheEntry)
		}
		cache.inline[cache.inlineCount] = semanticCacheEntry{identity, entry}
		cache.inlineCount++
	} else {
		if cache.entries == nil {
			cache.entries = make(map[immutableSpan]semanticValueEntry)
		}
		cache.entries[identity] = entry
	}
	cache.retainedBytes += entry.retainedBytes(value) - previousBytes
}

func (cache *semanticCache) normalize(value Value) Value {
	raw, _ := cache.normalizeObserved(value, nil, EngineRegion{})
	return Value{raw: raw}
}

func (cache *semanticCache) normalizeObserved(value Value, trace *MaterializationTrace, region EngineRegion) (string, bool) {
	if cache == nil {
		return normalizeWireString(value.raw, trace, region)
	}
	entry, _ := cache.lookup(value)
	if entry.hasNormalized {
		return entry.normalized.raw, entry.stable
	}
	// Metering can prove this immutable spelling already needs no changes.
	// Only borrow identity facts; normalized copies stay in this local cache.
	if cache.normalizationFacts != nil && len(value.raw) >= semanticCacheMinBytes {
		fact, ok := cache.normalizationFacts.lookup(value)
		if ok && fact.hasNormalized && fact.normalized == value {
			return value.raw, fact.stable
		}
	}
	raw, stable, singleString := normalizeWireStringWithKind(value.raw, trace, region)
	entry.normalized, entry.hasNormalized, entry.stable = Value{raw: raw}, true, stable
	if singleString && stable && !entry.hasMetrics {
		entry.metrics = semanticMetrics{bytes: len(raw), nodes: 1, depth: 0}
		entry.hasMetrics = true
	}
	if len(value.raw) >= semanticCacheMinBytes {
		cache.store(value, entry)
	}
	return raw, stable
}

// --- semantic_compare.go ---

func comparableSemantic(input any) (Value, error) {
	switch value := input.(type) {
	case *Request:
		copy := *value
		copy.Source, copy.SchemaVersion, copy.Native = Identity{}, 0, nil
		copy.Content = comparableNodes(copy.Content)
		copy.Tools = append([]Tool(nil), value.Tools...)
		for index := range copy.Tools {
			copy.Tools[index].Native = nil
		}
		return EncodeValue(copy)
	case *Response:
		copy := *value
		copy.Metadata = comparableMetadata(value.Metadata)
		copy.Source, copy.SchemaVersion, copy.Native = Identity{}, 0, nil
		copy.Content = comparableNodes(copy.Content)
		return EncodeValue(copy)
	case Event:
		value.Metadata = comparableMetadata(value.Metadata)
		if value.Control != nil {
			control := *value.Control
			control.Source, control.FrameNumber = Provenance{}, 0
			value.Control = &control
		}
		value.Source, value.SchemaVersion, value.Native = Identity{}, 0, nil
		if value.Unmapped != nil {
			copy := *value.Unmapped
			copy.Source = Provenance{}
			value.Unmapped = &copy
		}
		if value.Item != nil {
			item := comparableNodes([]Node{*value.Item})[0]
			value.Item = &item
		}
		if value.Response != nil {
			response := *value.Response
			response.Metadata = comparableMetadata(response.Metadata)
			response.Source, response.SchemaVersion, response.Native = Identity{}, 0, nil
			response.Content = comparableNodes(response.Content)
			value.Response = &response
		}
		if value.Request != nil {
			request := *value.Request
			request.Source, request.SchemaVersion, request.Native = Identity{}, 0, nil
			request.Content = comparableNodes(request.Content)
			request.Tools = append([]Tool(nil), request.Tools...)
			for index := range request.Tools {
				request.Tools[index].Native = nil
			}
			value.Request = &request
		}
		return EncodeValue(value)
	case []Event:
		items := make([]Value, len(value))
		for index, event := range value {
			converted, err := comparableSemantic(event)
			if err != nil {
				return Value{}, err
			}
			items[index] = converted
		}
		return EncodeValue(items)
	default:
		return EncodeValue(input)
	}
}

func comparableNodes(nodes []Node) []Node {
	copy := append([]Node(nil), nodes...)
	for index := range copy {
		copy[index] = CanonicalReasoning(copy[index])
		copy[index].Metadata = comparableMetadata(copy[index].Metadata)
		copy[index].Native = nil
		copy[index].Source = nil
		copy[index].Children = comparableNodes(copy[index].Children)
		if copy[index].ReasoningContent != nil {
			parts := comparableNodes(copy[index].ReasoningContent)
			if parts == nil {
				parts = []Node{}
			}
			copy[index].ReasoningContent = parts
		}
	}
	return copy
}

type capabilityEvidence struct {
	observed             CapabilitySet
	hasFunctionLifecycle bool
	hasFreeTextLifecycle bool
}

func observeCapabilities(value any) capabilityEvidence {
	evidence := capabilityEvidence{observed: CapabilitySet{}}
	switch semantic := value.(type) {
	case *Request:
		if !semantic.Parameters["outputConstraint"].IsZero() {
			evidence.observed[OutputConstraintsCapability] = true
		}
		if semantic.SchemaVersion == ProtocolCoreVersion && semantic.Reasoning != nil && semantic.Reasoning.HistoryRetention.IsString("all") {
			evidence.observed[ReasoningHistoryRetentionCapability] = true
		}
		evidence.nodes(semantic.Content)
		evidence.cache(semantic.Cache)
		evidence.resources(semantic.Resources)
		definitions := map[string]ToolKind{}
		for _, tool := range semantic.Tools {
			switch tool.Kind {
			case FunctionTool:
				evidence.observed[FunctionToolsCapability] = true
			case FreeTextTool:
				evidence.observed[FreeTextToolsCapability] = true
			case ServerTool:
				evidence.observed[ServerToolsCapability] = true
			case OpaqueTool:
				evidence.observed[NativeExtensionsCapability] = true
			}
			if !tool.Name.IsZero() {
				definitions[tool.Name.raw] = tool.Kind
			}
			evidence.cache(tool.Cache)
		}
		calls := map[string]InputKind{}
		var visit func([]Node)
		visit = func(nodes []Node) {
			for _, node := range nodes {
				if node.Kind == ToolCallNode && node.Input != nil {
					kind := definitions[node.Name.raw]
					if (kind == FunctionTool && node.Input.Kind == JSONInput) || (kind == FreeTextTool && node.Input.Kind == TextInput) {
						calls[node.CallID.raw] = node.Input.Kind
					}
				}
				if node.Kind == ToolResultNode {
					switch calls[node.CallID.raw] {
					case JSONInput:
						evidence.hasFunctionLifecycle = true
					case TextInput:
						evidence.hasFreeTextLifecycle = true
					}
				}
				visit(node.Children)
			}
		}
		visit(semantic.Content)
	case *Response:
		evidence.nodes(semantic.Content)
		if semantic.Usage != nil {
			evidence.observed[UsageCapability] = true
		}
	case []Event:
		for _, event := range semantic {
			if event.Type == ControlUpdated && event.controlReceipt != nil {
				evidence.observed[ControlStateCapability] = true
			}
			if event.Unmapped != nil {
				evidence.observed[NativeExtensionsCapability] = true
			}
			if event.Request != nil {
				requestEvidence := observeCapabilities(event.Request)
				for capability, supported := range requestEvidence.observed {
					evidence.observed[capability] = supported
				}
			}
			if event.Item != nil {
				evidence.nodes([]Node{*event.Item})
			}
			if event.Response != nil {
				evidence.nodes(event.Response.Content)
			}
			if event.Usage != nil || (event.Response != nil && event.Response.Usage != nil) {
				evidence.observed[UsageCapability] = true
			}
			if event.Media != nil {
				evidence.observed[RealtimeMediaCapability] = true
			}
			if isSessionControl(event.Type) {
				evidence.observed[SessionsCapability] = true
			}
			if event.Type == NativeEvent {
				evidence.observed[NativeExtensionsCapability] = true
			}
		}
	}
	return evidence
}

func (evidence *capabilityEvidence) nodes(nodes []Node) {
	for _, node := range nodes {
		switch node.Kind {
		case TextNode, RefusalNode:
			evidence.observed[TextCapability] = true
		case ImageNode:
			evidence.observed[ImagesCapability] = true
		case AudioNode:
			evidence.observed[AudioCapability] = true
		case VideoNode:
			evidence.observed[VideoCapability] = true
		case DocumentNode:
			evidence.observed[DocumentsCapability] = true
		case ReasoningNode:
			evidence.observed[ReasoningCapability] = true
		case OpaqueNode:
			evidence.observed[NativeExtensionsCapability] = true
		case ServerToolNode:
			evidence.observed[ServerToolsCapability] = true
		case ToolCallNode:
			if node.Input != nil && node.Input.Kind == JSONInput {
				evidence.observed[FunctionToolsCapability] = true
			}
			if node.Input != nil && node.Input.Kind == TextInput {
				evidence.observed[FreeTextToolsCapability] = true
			}
		}
		evidence.cache(node.Cache)
		evidence.resources(node.Resources)
		evidence.nodes(node.Children)
		evidence.nodes(node.ReasoningContent)
	}
}

func (evidence *capabilityEvidence) cache(intents []CacheIntent) {
	for _, intent := range intents {
		switch intent.Kind {
		case "breakpoint":
			evidence.observed[CacheBreakpointsCapability] = true
		case "key":
			evidence.observed[CacheKeysCapability] = true
		case "retention":
			evidence.observed[CacheRetentionCapability] = true
		case "resource":
			evidence.observed[CacheResourcesCapability] = true
		case "mode", "options.ttl":
			evidence.observed[CacheOptionsCapability] = true
		case "prewarm":
			evidence.observed[CachePrewarmCapability] = true
		}
	}
}

func (evidence *capabilityEvidence) resources(resources []Resource) {
	for _, resource := range resources {
		switch resource.Kind {
		case "signature":
			evidence.observed[SignaturesCapability] = true
		case "encrypted_content":
			evidence.observed[EncryptedReasoningCapability] = true
		case "session":
			evidence.observed[SessionsCapability] = true
		case "cache":
			evidence.observed[CacheResourcesCapability] = true
		case "file", "file_id":
			evidence.observed[DocumentsCapability] = true
		case "audio":
			evidence.observed[AudioCapability] = true
		case "container":
			evidence.observed[ServerToolsCapability] = true
		}
	}
}

// Metadata source paths are provenance; compare target field/value/ownership.
func comparableMetadata(items []ResponseMetadata) []ResponseMetadata {
	var out []ResponseMetadata
	for _, item := range items {
		// An explicitly declared empty canonical reference list has no links.
		// Opaque metadata keeps its source representation and exact presence.
		if item.Meaning == "url-references" && item.References.IsArray() && !hasMetadataArrayItems(item.References) {
			continue
		}
		item.Path = ""
		item.SourceCodec = ""
		out = append(out, item)
	}
	return out
}

// --- semantic_document.go ---

func normalizeMappingSemantic[T any](input T, limits Limits) T {
	value := reflect.ValueOf(input)
	plan := typedLimitPlans[value.Type()]
	owned := cloneSemantic(value, plan)
	cache := semanticCache{limits: limits}
	cache.normalizeDocument(owned, plan)
	return owned.Interface().(T)
}

// normalizeDocument preserves the semantic JSON boundary on owned containers.
func (cache *semanticCache) normalizeDocument(value reflect.Value, _ *typedPlan) {
	normalizeCoreSemantic(value, cache)
}

func (cache *semanticCache) normalizeObject(object Object) {
	for key, value := range object {
		if value.IsZero() {
			continue
		}
		if normalized := cache.normalize(value); normalized != value {
			object[key] = normalized
		}
	}
}

func normalizeSemanticString(value string) string {
	if utf8.ValidString(value) {
		return value
	}
	raw, _ := sonic.ConfigStd.Marshal(value)
	var normalized string
	_ = sonic.ConfigStd.Unmarshal(raw, &normalized)
	return normalized
}

// Preserve the encoder's sorted-key collision order when invalid UTF-8 keys
// normalize to the same decoded spelling. Values keep their existing ownership.
func normalizeSemanticKeys[M ~map[string]V, V any](value M) M {
	hasInvalidKey := false
	for key := range value {
		if !utf8.ValidString(key) {
			hasInvalidKey = true
			break
		}
	}
	if !hasInvalidKey {
		return value
	}
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	normalized := make(M, len(value))
	for _, key := range keys {
		normalized[normalizeSemanticString(key)] = value[key]
	}
	return normalized
}

// cloneSemantic owns mutable Core containers while sharing immutable Values.
func cloneSemantic(value reflect.Value, _ *typedPlan) reflect.Value {
	return cloneCoreSemantic(value.Interface())
}

func wireSpanStringUnchanged(text string) bool { return wire.SpanStringUnchanged(text) }

func scanJSONStringUnchanged(raw string, offset int) (int, bool) {
	return wire.ScanJSONStringUnchanged(raw, offset)
}

// --- semantic_equivalence.go ---

func comparableConversation(nodes []Node) []Node {
	var result []Node
	for _, node := range nodes {
		if node.Kind != MessageNode || !node.ID.IsZero() || !node.Status.IsZero() || len(node.Attributes) > 0 || len(node.Metadata) > 0 || len(node.Cache) > 0 || len(node.Resources) > 0 || !node.Payload.IsZero() || node.Input != nil || !node.Name.IsZero() || !node.CallID.IsZero() || len(node.Children) == 0 {
			result = append(result, node)
			continue
		}
		var children []Node
		flush := func() {
			if len(children) > 0 {
				copy := node
				copy.Children = children
				result = append(result, copy)
				children = nil
			}
		}
		for _, child := range node.Children {
			isCall := child.Kind == ToolCallNode && node.Role.IsString("assistant")
			isResult := child.Kind == ToolResultNode && (node.Role.IsString("user") || node.Role.IsString("tool"))
			isThinking := child.Kind == ReasoningNode && node.Role.IsString("assistant")
			if isCall || isResult || isThinking {
				flush()
				result = append(result, child)
			} else {
				children = append(children, child)
			}
		}
		flush()
	}
	return result
}

// Wire counters cannot carry the gateway's observed/inferred provenance.
// Compare present counts while retaining that provenance in runtime accounting.
// The uncached subtotal is redundant only when its arithmetic is exact.
func comparableWireUsage(usage *Usage) *Usage {
	if usage == nil {
		return nil
	}
	copy := &Usage{ExecutionSpeed: usage.ExecutionSpeed, Executions: usage.Executions}
	normalize := func(value *Counter) *Counter {
		if value == nil {
			return nil
		}
		return &Counter{Count: value.Count, Origin: ObservedCount}
	}
	copy.Input, copy.Output, copy.Total = normalize(usage.Input), normalize(usage.Output), normalize(usage.Total)
	copy.CacheRead, copy.CacheCreation = normalize(usage.CacheRead), normalize(usage.CacheCreation)
	for name, value := range usage.Details {
		if name == "uncached_input_tokens" && usage.Input != nil {
			expected := usage.Input.Count
			for _, cached := range []*Counter{usage.CacheRead, usage.CacheCreation} {
				if cached != nil {
					expected -= cached.Count
				}
			}
			if expected == value.Count {
				continue
			}
		}
		if copy.Details == nil {
			copy.Details = map[string]Counter{}
		}
		copy.Details[name] = Counter{Count: value.Count, Origin: ObservedCount}
	}
	return copy
}

func equivalentRequest(request *Request) *Request {
	copy := *request
	copy.Content = comparableConversation(request.Content)
	copy.Tools = comparableToolOptions(request.Tools)
	// Client delivery preferences and upstream accounting controls are hop-local.
	copy.ClientOutput = nil
	copy.OutputLimitDefault = false
	return &copy
}

// Wire defaults and explicit booleans can express the same tool constraint.
// Only declared defaults are normalized; unknown options remain in the comparison.
func comparableToolOptions(tools []Tool) []Tool {
	result := append([]Tool(nil), tools...)
	for index := range result {
		tool := &result[index]
		if tool.Kind != FunctionTool {
			continue
		}
		options := Object{}
		for name, value := range tool.Options {
			options[name] = value
		}
		strict, defaultMode := options["strict"], options["strictDefault"]
		if strict.IsZero() || strict.IsNull() {
			if defaultMode.IsString("disabled") {
				delete(options, "strict")
				delete(options, "strictDefault")
			}
		} else if strict.raw == "true" || strict.raw == "false" {
			if strict.raw == "false" {
				delete(options, "strict")
			}
			if defaultMode.IsString("disabled") || defaultMode.IsString("automatic") {
				delete(options, "strictDefault")
			}
		}
		tool.Options = options
	}
	return result
}

func equivalentResponse(response *Response) *Response {
	copy := *response
	copy.Content = comparableConversation(response.Content)
	copy.Usage = comparableWireUsage(response.Usage)
	return &copy
}

// --- semantic_range_association.go ---

const responseRangeAssociation = "response"

// Association keys describe original owners, independently of target IDs.
// They are private receipts, exposed only by the read-only range projection.
func makeRangeNodeIdentity(parent string, node Node, index int) string {
	identity := "index:" + strconv.Itoa(index)
	if !node.ID.IsZero() && !node.ID.IsNull() {
		var name string
		if node.ID.Decode(&name) == nil {
			identity = "id:" + name
		} else {
			identity = "value:" + node.ID.raw
		}
	}
	digest := sha256.Sum256([]byte(parent + "\x00" + identity))
	return hex.EncodeToString(digest[:])
}

func readRangeNodeAssociation(parent string, node Node, index int) string {
	if node.rangeAssociation != "" {
		return node.rangeAssociation
	}
	return makeRangeNodeIdentity(parent, node, index)
}

func visitRangeAssociations(nodes []Node, parent string, visit func(*Node, string)) {
	for index := range nodes {
		node := &nodes[index]
		key := makeRangeNodeIdentity(parent, *node, index)
		visit(node, key)
		visitRangeAssociations(node.Children, key+"/children", visit)
		visitRangeAssociations(node.ReasoningContent, key+"/reasoningContent", visit)
	}
}

func selectRangeResponse(document any) *Response {
	switch current := document.(type) {
	case *Response:
		return current
	case *Event:
		return current.Response
	default:
		return nil
	}
}

func bindRangeAssociations(document any) {
	response := selectRangeResponse(document)
	if response == nil || !hasRangeMetadata(response.Content) {
		return
	}
	visitRangeAssociations(response.Content, responseRangeAssociation+"/content", func(node *Node, key string) {
		if node.rangeAssociation == "" {
			node.rangeAssociation = key
		}
	})
}

func hasRangeMetadata(nodes []Node) bool {
	for _, node := range nodes {
		if len(node.Metadata) != 0 || hasRangeMetadata(node.Children) || hasRangeMetadata(node.ReasoningContent) {
			return true
		}
	}
	return false
}

func captureRangeAssociations(document any) map[string]string {
	response := selectRangeResponse(document)
	if response == nil {
		return nil
	}
	var bindings map[string]string
	visitRangeAssociations(response.Content, responseRangeAssociation+"/content", func(node *Node, key string) {
		if node.rangeAssociation == "" {
			return
		}
		if bindings == nil {
			bindings = map[string]string{}
		}
		if _, exists := bindings[key]; exists {
			bindings[key] = "" // Ambiguous authored identity grants no original owner.
		} else {
			bindings[key] = node.rangeAssociation
		}
	})
	return bindings
}

func restoreRangeAssociations(document any, bindings map[string]string) {
	response := selectRangeResponse(document)
	if response == nil || len(bindings) == 0 {
		return
	}
	visitRangeAssociations(response.Content, responseRangeAssociation+"/content", func(node *Node, key string) {
		node.rangeAssociation = bindings[key]
	})
}

// --- semantic_range_event.go ---

var semanticRangeEventSchema = ValueSchema{Type: ObjectType, Properties: map[string]ValueSchema{
	"type": {Type: StringType}, "responseId": {Type: AnyType}, "itemId": {Type: AnyType},
	"parentId": {Type: AnyType}, "collection": {Type: StringType}, "delta": {Type: AnyType},
	"metadata": {Type: ArrayType, Items: &ValueSchema{Type: AnyType}},
	"item": {Type: ObjectType, Properties: map[string]ValueSchema{
		"kind": {Type: StringType}, "payload": {Type: AnyType},
		"metadata": {Type: ArrayType, Items: &ValueSchema{Type: AnyType}},
	}},
}}

func captureEventRangeOrigin(event Event) *Event {
	origin := &Event{Type: event.Type, ResponseID: event.ResponseID, ItemID: event.ItemID,
		ParentID: event.ParentID, Collection: event.Collection, Delta: event.Delta, Metadata: slices.Clone(event.Metadata)}
	if event.Item != nil {
		origin.Item = &Node{Kind: event.Item.Kind, Payload: event.Item.Payload, Metadata: slices.Clone(event.Item.Metadata)}
	}
	return origin
}

func sameEventRangeInput(before, after *Event) bool {
	if before.Type != after.Type || before.ResponseID != after.ResponseID || before.ItemID != after.ItemID ||
		before.ParentID != after.ParentID || before.Collection != after.Collection || before.Delta != after.Delta ||
		!slices.Equal(before.Metadata, after.Metadata) {
		return false
	}
	if before.Item == nil || after.Item == nil {
		return before.Item == after.Item
	}
	return before.Item.Kind == after.Item.Kind && before.Item.Payload == after.Item.Payload && slices.Equal(before.Item.Metadata, after.Item.Metadata)
}

func semanticRangeEvaluation(ctx context.Context, event *Event, limits Limits) evaluation {
	read := func(pointer []string) (JSONOutput, error) { return readSemanticRangeEvent(event, pointer) }
	return evaluation{ctx: ctx, coreDocument: event, inputReader: read, rootReader: read, valueReader: &valueReader{},
		budget: &evaluationBudget{limits: limits, stepLimit: limits.Nodes}}
}

// Whole-object reads expose the same projection as statically bound paths.
// Direct field reads borrow immutable leaves without copying the event body.
func readSemanticRangeEvent(event *Event, pointer []string) (JSONOutput, error) {
	if len(pointer) != 0 {
		if pointer[0] == "item" && len(pointer) == 1 && event.Item != nil {
			item := Node{Kind: event.Item.Kind, Payload: event.Item.Payload, Metadata: event.Item.Metadata}
			return readCoreNode(item, nil, nil)
		}
		return readCoreEventOutput(event, pointer, nil)
	}
	return readRangeObject([]string{"type", "responseId", "itemId", "parentId", "collection", "delta", "metadata", "item"}, func(path []string) (JSONOutput, error) {
		return readSemanticRangeEvent(event, path)
	})
}

// ValidateEventReferences checks a core-only consumer without executing wire
// encoding or its state updates. State must belong to this consumer's stream;
// encoded streams perform this check as part of their encoding transaction.
func (compiled *Compiled) ValidateEventReferences(ctx context.Context, event Event, options EvaluationContext) (err error) {
	options, transaction, err := compiled.beginPackageTransaction(EncodeEvent, options)
	if err != nil {
		return err
	}
	defer func() { transaction.finish(err) }()
	if err = compiled.checkSemanticEventRanges(ctx, EncodeEvent, &event, options); err != nil {
		return err
	}
	if transaction != nil {
		transaction.keepSlots()
		transaction.bytes = transaction.retainedBytes()
		return transaction.checkSharedRetention()
	}
	return nil
}

func (compiled *Compiled) checkSemanticEventRanges(ctx context.Context, direction Direction, event *Event, options EvaluationContext) error {
	if err := compiled.ValidateResponseReferences(ctx, event.Response); err != nil {
		return err
	}
	if len(compiled.mappings[direction].semanticRanges) == 0 {
		return nil
	}
	before := event.rangeOrigin
	unchanged := false
	if before == nil {
		before = event // Authored core input is its own baseline, like wire preview.
		unchanged = true
	} else {
		unchanged = sameEventRangeInput(before, event)
	}
	limits := compiled.limits
	afterEval := semanticRangeEvaluation(ctx, event, limits)
	beforeEval := afterEval
	if !unchanged {
		beforeEval = semanticRangeEvaluation(ctx, before, limits)
	}
	return compiled.checkSemanticRangeInputs(direction, options.packageTransaction, beforeEval, afterEval, unchanged)
}

func (compiled *Compiled) checkSemanticRangeInputs(direction Direction, transaction *packageStreamTransaction, before, after evaluation, unchanged bool) error {
	declarations := compiled.mappings[direction].semanticRanges
	if len(declarations) == 0 {
		return nil
	}
	if transaction.semanticRanges == nil && transaction.previous != nil && transaction.previous.semanticRanges != nil {
		copy := *transaction.previous.semanticRanges
		copy.pending = nil
		transaction.semanticRanges = &copy
	}
	if err := consumeRangeDeclarations(&transaction.semanticRanges, declarations, before, after, unchanged); err != nil {
		return compiled.mappingError(direction, err)
	}
	if err := transaction.checkRetainedItems(0); err != nil {
		return err
	}
	return transaction.checkRetainedBytes(0)
}

// --- semantic_range_response.go ---

var semanticRangeResponseSchema = func() ValueSchema {
	node := &ValueSchema{Type: ObjectType, Properties: map[string]ValueSchema{
		"id": {Type: AnyType}, "association": {Type: StringType}, "kind": {Type: StringType}, "payload": {Type: AnyType},
		"metadata": {Type: ArrayType, Items: &ValueSchema{Type: AnyType}},
	}}
	node.Properties["children"] = ValueSchema{Type: ArrayType, Items: node}
	node.Properties["reasoningContent"] = ValueSchema{Type: ArrayType, Items: node}
	return ValueSchema{Type: ObjectType, Properties: map[string]ValueSchema{
		"id": {Type: AnyType}, "association": {Type: StringType}, "content": {Type: ArrayType, Items: node},
		"metadata": {Type: ArrayType, Items: &ValueSchema{Type: AnyType}},
	}}
}()

func inheritResponseRangeOrigin(before, after *Response) {
	if after == nil {
		return
	}
	if before == nil {
		after.rangeOrigin = &Response{}
		return
	}
	if before.SchemaVersion != ProtocolCoreVersion {
		return
	}
	after.rangeOrigin = before.rangeOrigin
	if after.rangeOrigin == nil && !sameResponseRangeInput(before, after) {
		after.rangeOrigin = &Response{ID: before.ID, Metadata: slices.Clone(before.Metadata), Content: captureRangeNodes(before.Content)}
	}
}

func captureRangeNodes(nodes []Node) []Node {
	if nodes == nil {
		return nil
	}
	result := make([]Node, len(nodes))
	for i, node := range nodes {
		result[i] = Node{rangeAssociation: node.rangeAssociation, ID: node.ID, Kind: node.Kind, Payload: node.Payload, Metadata: slices.Clone(node.Metadata),
			Children: captureRangeNodes(node.Children), ReasoningContent: captureRangeNodes(node.ReasoningContent)}
	}
	return result
}

func sameResponseRangeInput(before, after *Response) bool {
	return before.ID == after.ID && slices.Equal(before.Metadata, after.Metadata) && sameRangeNodes(before.Content, after.Content)
}

func sameRangeNodes(before, after []Node) bool {
	if len(before) != len(after) {
		return false
	}
	for i, node := range before {
		other := after[i]
		if node.ID != other.ID || node.Kind != other.Kind || node.Payload != other.Payload || !slices.Equal(node.Metadata, other.Metadata) ||
			!sameRangeNodes(node.Children, other.Children) || !sameRangeNodes(node.ReasoningContent, other.ReasoningContent) {
			return false
		}
	}
	return true
}

func readSemanticRangeResponse(response *Response, pointer []string) (JSONOutput, error) {
	if len(pointer) == 0 {
		return readRangeObject([]string{"id", "association", "content", "metadata"}, func(path []string) (JSONOutput, error) {
			return readSemanticRangeResponse(response, path)
		})
	}
	switch pointer[0] {
	case "association":
		return readOutputPointer(JSONLeaf(StringValue(responseRangeAssociation)), pointer[1:], nil)
	case "content":
		return readRangeNodes(response.Content, pointer[1:], responseRangeAssociation+"/content")
	case "id", "metadata":
		return readCoreResponseOutput(response, pointer, nil)
	default:
		return JSONOutput{}, nil
	}
}

func readRangeNodes(nodes []Node, pointer []string, parent string) (JSONOutput, error) {
	if len(pointer) != 0 {
		index, err := coreArrayIndex(pointer[0], len(nodes))
		if err != nil || index < 0 {
			return JSONOutput{}, err
		}
		return readRangeNode(nodes[index], pointer[1:], readRangeNodeAssociation(parent, nodes[index], index))
	}
	items := make([]JSONOutput, len(nodes))
	for i, node := range nodes {
		value, err := readRangeNode(node, nil, readRangeNodeAssociation(parent, node, i))
		if err != nil {
			return JSONOutput{}, err
		}
		items[i] = value
	}
	return JSONOutput{node: &jsonOutputNode{items: items}}, nil
}

func readRangeNode(node Node, pointer []string, association string) (JSONOutput, error) {
	if len(pointer) == 0 {
		return readRangeObject([]string{"id", "association", "kind", "payload", "metadata", "children", "reasoningContent"}, func(path []string) (JSONOutput, error) {
			return readRangeNode(node, path, association)
		})
	}
	switch pointer[0] {
	case "association":
		return readOutputPointer(JSONLeaf(StringValue(association)), pointer[1:], nil)
	case "children":
		return readRangeNodes(node.Children, pointer[1:], association+"/children")
	case "reasoningContent":
		return readRangeNodes(node.ReasoningContent, pointer[1:], association+"/reasoningContent")
	case "id", "kind", "payload", "metadata":
		return readCoreNode(node, pointer, nil)
	default:
		return JSONOutput{}, nil
	}
}

func readRangeObject(names []string, read func([]string) (JSONOutput, error)) (JSONOutput, error) {
	fields := make([]jsonOutputField, 0, len(names))
	for _, name := range names {
		value, err := read([]string{name})
		if err != nil {
			return JSONOutput{}, err
		}
		if !value.IsZero() {
			fields = append(fields, jsonOutputField{name, value})
		}
	}
	return JSONOutput{node: &jsonOutputNode{object: true, fields: fields}}, nil
}

func responseRangeEvaluation(ctx context.Context, response *Response, limits Limits) evaluation {
	read := func(pointer []string) (JSONOutput, error) { return readSemanticRangeResponse(response, pointer) }
	return evaluation{ctx: ctx, inputReader: read, rootReader: read, valueReader: &valueReader{},
		budget: &evaluationBudget{limits: limits, stepLimit: limits.Nodes}}
}

// ValidateResponseReferences checks core reference associations independently of
// wire encoding. Agent collection uses the same boundary as client responses.
func (compiled *Compiled) ValidateResponseReferences(ctx context.Context, response *Response) error {
	declarations := compiled.mappings[EncodeResponse].semanticRanges
	if len(declarations) == 0 || response == nil {
		return nil
	}
	before := response.rangeOrigin
	if before == nil {
		before = response
	}
	prior := responseRangeEvaluation(ctx, before, compiled.limits)
	after := prior
	if before != response {
		after = responseRangeEvaluation(ctx, response, compiled.limits)
	}
	if err := checkResponseRangeDeclarations(declarations, prior, after, before == response); err != nil {
		return compiled.mappingError(EncodeResponse, err)
	}
	return nil
}

// --- typed_limits.go ---

const typedMeterTraversalDepth = 256

//go:generate go run -tags=semanticmeter_bootstrap ../internal/semanticmeter

type typedMeter struct {
	limits              Limits
	bytes, nodes, depth int
	maxDepth            int
	maxRawBytes         int
	cache               *semanticCache
	cacheLimits         Limits
	shouldCache         bool
	shouldNormalize     bool
	coreSlotStrings     bool
	ctx                 context.Context
}

type typedField struct {
	index               int
	keyBytes            int
	omitEmpty, omitZero bool
	plan                *typedPlan
}

type typedPlan struct {
	kind        reflect.Kind
	isJSON      bool
	isSupported bool
	fields      []typedField
	element     *typedPlan
}

var typedLimitPlans = buildTypedLimitPlans()

// Plans are built once for fixed semantic roots, then are read-only. Every
// exported field participates, so adding a model field cannot evade metering.
func buildTypedLimitPlans() map[reflect.Type]*typedPlan {
	plans := map[reflect.Type]*typedPlan{}
	jsonType := reflect.TypeFor[Value]()
	marshaler := reflect.TypeFor[interface{ MarshalJSON() ([]byte, error) }]()
	var build func(reflect.Type) *typedPlan
	build = func(kind reflect.Type) *typedPlan {
		if plan := plans[kind]; plan != nil {
			return plan
		}
		plan := &typedPlan{kind: kind.Kind(), isSupported: true}
		plans[kind] = plan
		if kind == jsonType {
			plan.isJSON = true
			return plan
		}
		if kind.Implements(marshaler) || reflect.PointerTo(kind).Implements(marshaler) {
			plan.isSupported = false
			return plan
		}
		switch kind.Kind() {
		case reflect.Pointer, reflect.Slice:
			plan.element = build(kind.Elem())
		case reflect.Map:
			plan.isSupported = kind.Key().Kind() == reflect.String
			plan.element = build(kind.Elem())
		case reflect.Struct:
			for index := range kind.NumField() {
				field := kind.Field(index)
				if !field.IsExported() {
					continue
				}
				tag := strings.Split(field.Tag.Get("json"), ",")
				if tag[0] == "-" {
					continue
				}
				if field.Anonymous || tag[0] == "" {
					plan.isSupported = false
					continue
				}
				entry := typedField{index: index, keyBytes: jsonStringBytes(tag[0]), plan: build(field.Type)}
				for _, option := range tag[1:] {
					switch option {
					case "omitempty":
						entry.omitEmpty = true
					case "omitzero":
						entry.omitZero = true
					default:
						plan.isSupported = false
					}
				}
				plan.fields = append(plan.fields, entry)
			}
		case reflect.String, reflect.Bool, reflect.Int, reflect.Int64:
		default:
			plan.isSupported = false
		}
		return plan
	}
	rootPlans := map[reflect.Type]*typedPlan{}
	for _, root := range []reflect.Type{reflect.TypeFor[Request](), reflect.TypeFor[Response](), reflect.TypeFor[*Request](), reflect.TypeFor[*Response](), reflect.TypeFor[[]Event](), reflect.TypeFor[Event](), reflect.TypeFor[*Event](), reflect.TypeFor[*Node]()} {
		rootPlans[root] = build(root)
	}
	return rootPlans
}

func (meter *typedMeter) visitSemantic(value any) bool {
	if fits, supported := meter.visitGeneratedSemantic(value); supported {
		return fits
	}
	fits, _ := meter.visitReflectiveSemantic(value)
	return fits
}

func (meter *typedMeter) visitGeneratedSemantic(value any) (fits, supported bool) {
	return meter.visitTyped(value)
}

func (meter *typedMeter) visitReflectiveSemantic(value any) (fits, supported bool) {
	plan := typedLimitPlans[reflect.TypeOf(value)]
	if plan == nil {
		return false, false
	}
	return meter.visit(plan, reflect.ValueOf(value)), true
}

func (meter *typedMeter) visitDocumentContent(value []Node) bool {
	return meter.measureCoreNodes(value)
}

func (meter *typedMeter) hasNodeRegion(value []Node, reasoning bool) bool {
	if reasoning {
		return value != nil
	}
	return len(value) != 0
}

func (meter *typedMeter) visitNodeRegion(value []Node, _ bool) bool {
	return meter.measureCoreNodes(value)
}

func (meter *typedMeter) fits() bool {
	return meter.bytes <= meter.limits.BufferBytes && meter.nodes <= meter.limits.Nodes && meter.depth <= meter.limits.Depth &&
		meter.depth <= typedMeterTraversalDepth && (meter.ctx == nil || meter.ctx.Err() == nil)
}

func (meter *typedMeter) scalar(bytes int) bool {
	meter.bytes += bytes
	meter.nodes++
	return meter.fits()
}

func (meter *typedMeter) open() bool {
	meter.depth++
	meter.maxDepth = max(meter.maxDepth, meter.depth)
	return meter.scalar(1)
}

func (meter *typedMeter) close() bool {
	meter.depth--
	return meter.scalar(1)
}

func (meter *typedMeter) visit(plan *typedPlan, value reflect.Value) bool {
	if !plan.isSupported {
		return false
	}
	if plan.isJSON {
		return meter.raw(value.Field(0).String())
	}
	switch plan.kind {
	case reflect.Pointer:
		if value.IsNil() {
			return meter.scalar(4)
		}
		return meter.visit(plan.element, value.Elem())
	case reflect.String:
		return meter.scalar(jsonStringBytes(value.String()))
	case reflect.Bool:
		if value.Bool() {
			return meter.scalar(4)
		}
		return meter.scalar(5)
	case reflect.Int, reflect.Int64:
		var buffer [20]byte
		return meter.scalar(len(strconv.AppendInt(buffer[:0], value.Int(), 10)))
	case reflect.Struct:
		return meter.visitStruct(plan, value, -1, nil)
	case reflect.Slice:
		if value.IsNil() {
			return meter.scalar(4)
		}
		if !meter.open() {
			return false
		}
		for index := range value.Len() {
			if index > 0 {
				meter.bytes++
			}
			if !meter.visit(plan.element, value.Index(index)) {
				return false
			}
		}
		return meter.close()
	case reflect.Map:
		if value.IsNil() {
			return meter.scalar(4)
		}
		if !meter.open() {
			return false
		}
		iter := value.MapRange()
		count := 0
		for iter.Next() {
			if count > 0 {
				meter.bytes++
			}
			count++
			meter.bytes++
			if !meter.scalar(jsonStringBytes(iter.Key().String())) || !meter.visit(plan.element, iter.Value()) {
				return false
			}
		}
		return meter.close()
	}
	return false
}

func (meter *typedMeter) visitStruct(plan *typedPlan, value reflect.Value, regionIndex int, region func(*typedPlan) bool) bool {
	if !meter.open() {
		return false
	}
	count := 0
	for _, field := range plan.fields {
		child := value.Field(field.index)
		if field.omitZero && child.IsZero() || field.omitEmpty && isEmptyJSONField(child) {
			continue
		}
		if count > 0 {
			meter.bytes++
		}
		count++
		meter.bytes++
		if !meter.scalar(field.keyBytes) {
			return false
		}
		if field.index == regionIndex {
			if !region(field.plan) {
				return false
			}
		} else if !meter.visit(field.plan, child) {
			return false
		}
	}
	return meter.close()
}

func (meter *typedMeter) resourceError() error {
	if meter.bytes > meter.limits.BufferBytes {
		return resourceFailure("semantic", "bytes", meter.limits.BufferBytes, meter.bytes)
	}
	if meter.nodes > meter.limits.Nodes {
		return resourceFailure("semantic", "nodes", meter.limits.Nodes, meter.nodes)
	}
	if depth := min(meter.limits.Depth, typedMeterTraversalDepth); meter.depth > depth {
		return resourceFailure("semantic", "depth", depth, meter.depth)
	}
	return nil
}

func isEmptyJSONField(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Slice, reflect.Map, reflect.String:
		return value.Len() == 0
	case reflect.Pointer, reflect.Bool, reflect.Int, reflect.Int64:
		return value.IsZero()
	}
	return false
}

// raw measures the codec's compact, HTML-escaped Marshaler output. Value
// has already validated JSON; this walk never decodes numbers through float64.
func (meter *typedMeter) raw(raw string) bool {
	meter.maxRawBytes = max(meter.maxRawBytes, len(raw))
	if len(raw) < semanticCacheMinBytes {
		return meter.scanRaw(raw)
	}
	if meter.cache == nil && meter.shouldCache {
		meter.cache = &semanticCache{limits: meter.cacheLimits}
	}
	if meter.cache == nil {
		return meter.scanRaw(raw)
	}
	value := Value{raw: raw}
	entry, _ := meter.cache.lookup(value)
	if !entry.hasMetrics {
		local := typedMeter{limits: meter.limits, ctx: meter.ctx}
		if !local.scanRaw(raw) {
			return meter.scanRaw(raw)
		}
		entry.metrics = semanticMetrics{bytes: local.bytes, nodes: local.nodes, depth: local.maxDepth}
		entry.hasMetrics = true
		if !local.shouldNormalize && !entry.hasNormalized {
			entry.normalized, entry.hasNormalized, entry.stable = value, true, true
		}
		meter.cache.store(value, entry)
	}
	metric := entry.metrics
	depthLimit := min(meter.limits.Depth, typedMeterTraversalDepth)
	if metric.bytes > meter.limits.BufferBytes-meter.bytes || metric.nodes > meter.limits.Nodes-meter.nodes || metric.depth > depthLimit-meter.depth {
		return meter.scanRaw(raw)
	}
	meter.bytes += metric.bytes
	meter.nodes += metric.nodes
	meter.maxDepth = max(meter.maxDepth, meter.depth+metric.depth)
	return meter.fits()
}

func (meter *typedMeter) scanRaw(raw string) bool {
	if raw == "" {
		return false
	}
	for offset := 0; offset < len(raw); {
		switch raw[offset] {
		case ' ', '\t', '\r', '\n':
			meter.shouldNormalize = true
			offset++
		case ',', ':':
			meter.bytes++
			offset++
		case '{', '[':
			if !meter.open() {
				return false
			}
			offset++
		case '}', ']':
			if !meter.close() {
				return false
			}
			offset++
		case '"':
			end, unchanged := scanJSONStringUnchanged(raw, offset)
			length := end - offset
			if !unchanged {
				text := raw[offset+1 : end-1]
				// Literal HTML and line separators are always unescaped in valid
				// JSON; their escaped spellings contain no matching literal bytes.
				escapedBytes := 5 * (strings.Count(text, "<") + strings.Count(text, ">") + strings.Count(text, "&"))
				if strings.IndexByte(text, 0xe2) >= 0 {
					escapedBytes += 3 * (strings.Count(text, "\u2028") + strings.Count(text, "\u2029"))
				}
				length += escapedBytes
				meter.shouldNormalize = meter.shouldNormalize || escapedBytes != 0
				if !utf8.ValidString(text) {
					meter.shouldNormalize = true
					for index := 0; index < len(text); {
						_, width := utf8.DecodeRuneInString(text[index:])
						if width == 1 && text[index] >= utf8.RuneSelf {
							length += 5
						}
						index += width
					}
				}
			}
			if !meter.scalar(length) {
				return false
			}
			offset = end
		default:
			end := jsonValueEnd(raw, offset)
			if !meter.scalar(end - offset) {
				return false
			}
			offset = end
		}
	}
	return meter.fits()
}

func jsonStringBytes(value string) int {
	if !utf8.ValidString(value) {
		raw, _ := sonic.ConfigStd.Marshal(value)
		return len(raw)
	}
	length := 2
	for offset := 0; offset < len(value); {
		character := value[offset]
		if character >= utf8.RuneSelf {
			runeValue, width := utf8.DecodeRuneInString(value[offset:])
			if width == 1 || runeValue == '\u2028' || runeValue == '\u2029' {
				length += 6
			} else {
				length += width
			}
			offset += width
			continue
		}
		switch character {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			length += 2
		case '<', '>', '&':
			length += 6
		default:
			if character < 0x20 {
				length += 6
			} else {
				length++
			}
		}
		offset++
	}
	return length
}

func (meter *typedMeter) stringBytes(text string) int {
	if meter.coreSlotStrings {
		return vmStringBytes(text)
	}
	return jsonStringBytes(text)
}
