package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/bytedance/sonic/ast"
	"github.com/elysia-api/backend/internal/jsonutil"
	"github.com/elysia-api/backend/protocol/stream"
)

// --- stream_array.go ---

func verifyArrayPrefix(ctx context.Context, expected []Value, length, offset int, current func(int) (Value, error)) (int, error) {
	if len(expected) > length-offset {
		return offset, streamIssue(UpstreamContractViolation, "/buffer", "array snapshot removed retained items")
	}
	for _, previous := range expected {
		if err := ctx.Err(); err != nil {
			return offset, err
		}
		value, err := current(offset)
		if err != nil {
			return offset, err
		}
		if !equalValues(previous, value) {
			return offset, streamIssue(UpstreamContractViolation, "/buffer", "array snapshot changed the retained prefix")
		}
		offset++
	}
	return offset, nil
}

// --- stream_array_tracker.go ---

const streamDigestScratchBytes = 1024

const (
	streamDigestNull byte = iota
	streamDigestFalse
	streamDigestTrue
	streamDigestString
	streamDigestNumber
	streamDigestArray
	streamDigestObject
)

// streamArrayTracker retains only the semantic digest of the delivered prefix.
// Fixed-size element digests frame the chain without retaining encoded values.
type streamArrayTracker struct {
	digest [sha256.Size]byte
	count  int
}

func (tracker streamArrayTracker) update(ctx context.Context, items []JSONOutput, isSnapshot bool) (streamArrayTracker, int, error) {
	start, next := 0, tracker
	if isSnapshot {
		if len(items) < tracker.count {
			return tracker, 0, streamIssue(UpstreamContractViolation, "/array", "array snapshot shortened its delivered prefix")
		}
		start, next = tracker.count, streamArrayTracker{}
	} else if len(items) > math.MaxInt-tracker.count {
		return tracker, 0, streamIssue(LimitExceeded, "/array", "array item count exceeds its integer range")
	}
	hasher := streamValueHasher{ctx: ctx, digest: sha256.New()}
	for index, item := range items {
		digest, err := hasher.sum(item)
		if err != nil {
			return tracker, 0, err
		}
		next.append(digest)
		if isSnapshot && index+1 == start && next.digest != tracker.digest {
			return tracker, 0, streamIssue(UpstreamContractViolation, "/array", "array snapshot changed its delivered prefix")
		}
	}
	return next, start, nil
}

func (tracker *streamArrayTracker) append(digest [sha256.Size]byte) {
	var pair [2 * sha256.Size]byte
	copy(pair[:sha256.Size], tracker.digest[:])
	copy(pair[sha256.Size:], digest[:])
	tracker.digest = sha256.Sum256(pair[:])
	tracker.count++
}

// The reader borrows only within this hash operation. Neither parsed fields nor
// the hash workspace enter retained stream state.
type streamValueHasher struct {
	ctx     context.Context
	digest  hash.Hash
	reader  valueReader
	scratch [streamDigestScratchBytes]byte
}

func (hasher *streamValueHasher) sum(output JSONOutput) ([sha256.Size]byte, error) {
	hasher.digest.Reset()
	var digest [sha256.Size]byte
	if err := hasher.writeValue(output); err != nil {
		return digest, err
	}
	hasher.digest.Sum(digest[:0])
	return digest, nil
}

func (hasher *streamValueHasher) writeValue(output JSONOutput) error {
	if err := hasher.ctx.Err(); err != nil {
		return err
	}
	if output.node != nil {
		if output.node.object {
			if output.node.hasCanonicalKeys && output.node.hasSortedFields {
				hasher.writeTag(streamDigestObject)
				hasher.writeLength(output.node.fieldCount())
				for index := range output.node.fieldCount() {
					field := output.node.fieldAt(index)
					if err := hasher.writeString(field.key); err != nil {
						return err
					}
					if err := hasher.writeValue(field.value); err != nil {
						return err
					}
				}
				return nil
			}
			fields, err := plannedObjectFields(output)
			if err != nil {
				return err
			}
			hasher.writeTag(streamDigestObject)
			hasher.writeLength(len(fields))
			for _, field := range fields {
				if err := hasher.writeString(field.key); err != nil {
					return err
				}
				if err := hasher.writeValue(field.value); err != nil {
					return err
				}
			}
			return nil
		}
		return hasher.writeArray(output.node.directItems())
	}
	if output.value.IsZero() {
		return fmt.Errorf("array tracking requires present JSON members")
	}
	raw := strings.TrimSpace(output.value.raw)
	switch raw[0] {
	case '{':
		return hasher.writeObject(output.value)
	case '[':
		count, err := countPlannedArray(output)
		if err != nil {
			return err
		}
		items, err := newScalarArrayReader(output)
		if err != nil {
			return err
		}
		hasher.writeTag(streamDigestArray)
		hasher.writeLength(count)
		for item, more := items.next(); more; item, more = items.next() {
			if err := hasher.writeValue(item); err != nil {
				return err
			}
		}
		return nil
	case '"':
		text, err := readString(output.value)
		if err != nil {
			return err
		}
		hasher.writeTag(streamDigestString)
		return hasher.writeString(text)
	case 'n':
		hasher.writeTag(streamDigestNull)
	case 'f':
		hasher.writeTag(streamDigestFalse)
	case 't':
		hasher.writeTag(streamDigestTrue)
	default:
		hasher.writeTag(streamDigestNumber)
		coefficient, exponent := normalizeStreamNumber(raw)
		if err := hasher.writeString(coefficient); err != nil {
			return err
		}
		return hasher.writeString(exponent)
	}
	return nil
}


func (hasher *streamValueHasher) writeObject(value Value) error {
	fields, err := value.readObjectWithin(&hasher.reader)
	if err != nil {
		return err
	}
	hasher.writeTag(streamDigestObject)
	hasher.writeLength(len(fields))
	for _, key := range sortedKeys(fields) {
		if err := hasher.writeString(key); err != nil {
			return err
		}
		if err := hasher.writeValue(JSONLeaf(fields[key])); err != nil {
			return err
		}
	}
	return nil
}

func (hasher *streamValueHasher) writeArray(items []JSONOutput) error {
	hasher.writeTag(streamDigestArray)
	hasher.writeLength(len(items))
	for _, item := range items {
		if err := hasher.writeValue(item); err != nil {
			return err
		}
	}
	return nil
}

func (hasher *streamValueHasher) writeTag(tag byte) {
	hasher.scratch[0] = tag
	_, _ = hasher.digest.Write(hasher.scratch[:1])
}

func (hasher *streamValueHasher) writeLength(length int) {
	binary.LittleEndian.PutUint64(hasher.scratch[:8], uint64(length))
	_, _ = hasher.digest.Write(hasher.scratch[:8])
}

func (hasher *streamValueHasher) writeString(text string) error {
	hasher.writeLength(len(text))
	for len(text) != 0 {
		if err := hasher.ctx.Err(); err != nil {
			return err
		}
		count := copy(hasher.scratch[:], text)
		_, _ = hasher.digest.Write(hasher.scratch[:count])
		text = text[count:]
	}
	return nil
}

// Decimal spelling is normalized without expanding powers of ten. Even an
// exponent longer than a machine integer costs only its input length.
func normalizeStreamNumber(raw string) (string, string) {
	isNegative := raw[0] == '-'
	if isNegative {
		raw = raw[1:]
	}
	exponent := "0"
	if index := strings.IndexAny(raw, "eE"); index >= 0 {
		raw, exponent = raw[:index], raw[index+1:]
	}
	fractionDigits := 0
	if index := strings.IndexByte(raw, '.'); index >= 0 {
		fractionDigits = len(raw) - index - 1
	}
	first, last := -1, -1
	for index := range len(raw) {
		if raw[index] != '0' && raw[index] != '.' {
			if first < 0 {
				first = index
			}
			last = index
		}
	}
	if first < 0 {
		return "0", "0"
	}
	trailingZeros := len(raw) - last - 1
	if strings.IndexByte(raw[last+1:], '.') >= 0 {
		trailingZeros--
	}
	coefficient := strings.ReplaceAll(raw[first:last+1], ".", "")
	if isNegative {
		coefficient = "-" + coefficient
	}
	return coefficient, shiftDecimalExponent(exponent, trailingZeros-fractionDigits)
}

func shiftDecimalExponent(exponent string, shift int) string {
	isNegative := exponent[0] == '-'
	if exponent[0] == '-' || exponent[0] == '+' {
		exponent = exponent[1:]
	}
	exponent = strings.TrimLeft(exponent, "0")
	if exponent == "" {
		return strconv.Itoa(shift)
	}
	if shift == 0 {
		return signedDecimal(exponent, isNegative)
	}
	adjustment := strconv.Itoa(shift)
	isAdjustmentNegative := adjustment[0] == '-'
	if isAdjustmentNegative {
		adjustment = adjustment[1:]
	}
	if isNegative == isAdjustmentNegative {
		return signedDecimal(addDecimalDigits(exponent, adjustment), isNegative)
	}
	if len(exponent) < len(adjustment) || len(exponent) == len(adjustment) && exponent < adjustment {
		exponent, adjustment, isNegative = adjustment, exponent, isAdjustmentNegative
	}
	return signedDecimal(subtractDecimalDigits(exponent, adjustment), isNegative)
}

func signedDecimal(digits string, isNegative bool) string {
	if digits == "" || digits == "0" {
		return "0"
	}
	if isNegative {
		return "-" + digits
	}
	return digits
}

func addDecimalDigits(left, right string) string {
	output := make([]byte, max(len(left), len(right))+1)
	carry, a, b := 0, len(left)-1, len(right)-1
	for position := len(output) - 1; position >= 0; position-- {
		value := carry
		if a >= 0 {
			value += int(left[a] - '0')
			a--
		}
		if b >= 0 {
			value += int(right[b] - '0')
			b--
		}
		output[position], carry = byte(value%10)+'0', value/10
	}
	return strings.TrimLeft(string(output), "0")
}

func subtractDecimalDigits(left, right string) string {
	output := make([]byte, len(left))
	borrow, b := 0, len(right)-1
	for position := len(output) - 1; position >= 0; position-- {
		value := int(left[position]-'0') - borrow
		if b >= 0 {
			value -= int(right[b] - '0')
			b--
		}
		borrow = 0
		if value < 0 {
			value += 10
			borrow = 1
		}
		output[position] = byte(value) + '0'
	}
	return strings.TrimLeft(string(output), "0")
}

// --- stream_budget.go ---

const retainedSequenceBytes = 2 * (8 + sha256.Size)

// StreamResource is request-owned protocol state that can share a stream budget.
// Only protocol holders can contribute accounting; mappings cannot create it.
type StreamResource interface {
	bindStreamBudget(*StreamBudget) error
}

// StreamBudget bounds retained state across one stream's execution and validation
// owners. Like those owners, it belongs to a single goroutine. Limits must already
// be validated; binding a holder never expands either side's limits.
type StreamBudget struct {
	limits    Limits
	items     int
	bytes     int
	failure   error
	sequences []*SequenceTracker
}

// NewStreamBudget creates an empty aggregate for validated protocol limits.
func NewStreamBudget(limits Limits) *StreamBudget { return &StreamBudget{limits: limits} }

func NewObservedStreamBudget(_ context.Context, limits Limits) *StreamBudget {
	return &StreamBudget{limits: limits}
}

// Bind joins existing holders before processing input. Rebinding the same holder
// to this budget is harmless; a holder cannot belong to two live streams.
func (budget *StreamBudget) Bind(resources ...StreamResource) error {
	for _, resource := range resources {
		if err := resource.bindStreamBudget(budget); err != nil {
			return err
		}
	}
	return nil
}

// Check reports whether this stream can still publish output. Capacity failure
// closes the aggregate even if cleanup subsequently releases its retained state.
func (budget *StreamBudget) Check() error {
	if err := budget.check(budget.items, budget.bytes); err != nil {
		return err
	}
	budget.trimHistory()
	return nil
}

func (budget *StreamBudget) check(items, bytes int) error {
	if budget.failure != nil {
		return budget.failure
	}
	for _, sequence := range budget.sequences {
		if sequence.Count() != 0 {
			bytes += retainedSequenceBytes // The latest sequence is a fixed lane fact.
		}
	}
	if items > budget.limits.StateItems {
		budget.failure = resourceFailure("stream", "state_items", budget.limits.StateItems, items)
	} else if bytes > budget.limits.BufferBytes {
		budget.failure = resourceFailure("stream", "state_bytes", budget.limits.BufferBytes, bytes)
	}
	return budget.failure
}

func (budget *StreamBudget) trimHistory() {
	if budget.failure != nil || len(budget.sequences) == 0 {
		return
	}
	bytes, history := budget.bytes, 0
	for _, sequence := range budget.sequences {
		if sequence.Count() != 0 {
			bytes += retainedSequenceBytes
			history += sequence.Count() - 1
		}
	}
	capacity := min(budget.limits.StateItems-budget.items, (budget.limits.BufferBytes-bytes)/retainedSequenceBytes)
	// Optional history yields only after a successful state change. Prospective
	// checks cannot evict evidence for a transaction that might still roll back.
	for history > 0 && history > capacity {
		var longest *SequenceTracker
		for _, sequence := range budget.sequences {
			if sequence.Count() > 1 && (longest == nil || sequence.Count() > longest.Count()) {
				longest = sequence
			}
		}
		longest.DropOldest()
		history--
	}
}

func (budget *StreamBudget) constrain(limits Limits) {
	budget.limits.StateItems = min(budget.limits.StateItems, limits.StateItems)
	budget.limits.BufferBytes = min(budget.limits.BufferBytes, limits.BufferBytes)
}

// A reservation records the holder's last committed contribution. Prospective
// checks substitute that contribution; they never publish a partial transaction.
type streamReservation struct {
	budget       *StreamBudget
	items, bytes int
}

func (reservation *streamReservation) bind(budget *StreamBudget, items, bytes int) error {
	if reservation.budget != nil {
		if reservation.budget == budget {
			return budget.Check()
		}
		return operationMetadataError("/state", "retained state already belongs to another stream budget")
	}
	if err := budget.check(budget.items+items, budget.bytes+bytes); err != nil {
		return err
	}
	reservation.budget = budget
	reservation.commit(items, bytes)
	return nil
}

func (reservation *streamReservation) check(items, bytes int) error {
	if budget := reservation.budget; budget != nil {
		return budget.check(budget.items-reservation.items+items, budget.bytes-reservation.bytes+bytes)
	}
	return nil
}

func (reservation *streamReservation) commit(items, bytes int) {
	if budget := reservation.budget; budget != nil {
		budget.items += items - reservation.items
		budget.bytes += bytes - reservation.bytes
		reservation.items, reservation.bytes = items, bytes
		budget.trimHistory()
	}
}

func (reservation *streamReservation) release() {
	reservation.commit(0, 0)
	reservation.budget = nil
}

func (state *EvaluationState) bindStreamBudget(budget *StreamBudget) error {
	for key := range state.packageStates {
		budget.constrain(key.compiled.limits)
	}
	if err := state.retention.bind(budget, state.packageStateItems, state.packageStateBytes); err != nil {
		return err
	}
	for _, validation := range state.sourceStreams {
		if err := validation.bindStreamBudget(budget); err != nil {
			return err
		}
	}
	return nil
}

func (validation *WireStreamValidation) bindStreamBudget(budget *StreamBudget) error {
	state := validation.packageStream
	if state == nil {
		return operationMetadataError("/state", "shared wire accounting requires a package stream")
	}
	budget.constrain(state.limits)
	return state.retention.bind(budget, state.retainedItems(), state.retainedBytes())
}

func (state *packageStreamValidation) retainedItems() int {
	return state.entityCount + state.identityItems + state.rangeItems
}

func (state *packageStreamValidation) retainedBytes() int {
	return state.identityBytes + state.snapshotBytes + state.retainedSlotBytes() + state.bufferedBytes + state.rangeBytes
}

func (state *packageStreamValidation) commitRetention() error {
	if state.retention.budget == nil {
		return nil
	}
	items, bytes := state.retainedItems(), state.retainedBytes()
	if err := state.retention.check(items, bytes); err != nil {
		return err
	}
	state.retention.commit(items, bytes)
	return nil
}

func (transaction *packageStreamTransaction) checkSharedRetention() error {
	if transaction.owner.retention.budget == nil {
		return nil
	}
	items := transaction.owner.packageStateItems + transaction.retainedItems()
	bytes := transaction.owner.packageStateBytes + transaction.bytes
	if transaction.previous != nil {
		items -= transaction.previous.items
		bytes -= transaction.previous.bytes
	}
	return transaction.owner.retention.check(items, bytes)
}

// --- stream_budget_owners.go ---

func (replay *EventReplay) bindStreamBudget(budget *StreamBudget) error {
	if replay.isReleased {
		return operationMetadataError("/state", "released replay cannot join a stream budget")
	}
	if replay.retention.budget == budget {
		return budget.Check()
	}
	budget.constrain(replay.limits)
	if err := replay.retention.bind(budget, replay.retainedItems(), replay.retainedBytes()); err != nil {
		return err
	}
	budget.sequences = append(budget.sequences, replay.sequence)
	return budget.Check()
}

func (collector *ResponseCollector) bindStreamBudget(budget *StreamBudget) error {
	if err := collector.replay.bindStreamBudget(budget); err != nil {
		return err
	}
	return collector.retention.bind(budget, collector.ownedItems(), collector.bytes)
}

func (collector *ResponseCollector) ownedItems() int {
	return collector.snapshotItems + len(collector.response.Metadata) + len(collector.response.Attributes) + len(collector.unmapped) + collector.metadataItems + collector.usageItems
}

func (binding *ContinuationBinding) bindStreamBudget(budget *StreamBudget) error {
	if binding.deliveryAborted {
		return operationMetadataError("/state", "aborted continuation cannot join a stream budget")
	}
	budget.constrain(binding.compiled.limits)
	return binding.retention.bind(budget, len(binding.entries), binding.bytes+binding.tokenView.bytes)
}

func (state *ConversionEventState) bindStreamBudget(budget *StreamBudget) error {
	if state.isReleased {
		return operationMetadataError("/state", "released conversion cannot join a stream budget")
	}
	if state.retention.budget == budget {
		return budget.Check()
	}
	return state.retention.bind(budget, state.retainedItems(), state.retainedBytes())
}

func (state *ConversionEventState) retainedItems() int {
	return len(state.pending)
}

func (state *ConversionEventState) retainedBytes() int {
	return state.bytes + state.openBytes
}

func (state *ConversionEventState) commitRetention() error {
	items, bytes := state.retainedItems(), state.retainedBytes()
	if err := state.retention.check(items, bytes); err != nil {
		return err
	}
	state.retention.commit(items, bytes)
	return nil
}

func (state *ConversionEventState) setOpen(key string, isOpen bool) {
	if state.open[key] == isOpen {
		return
	}
	if isOpen {
		state.open[key] = true
		state.openBytes += len(key)
	} else {
		delete(state.open, key)
		state.openBytes -= len(key)
	}
}

func (replay *EventReplay) releaseRetention() {
	if budget := replay.retention.budget; budget != nil {
		budget.removeSequence(replay.sequence)
	}
	replay.retention.release()
}

func (budget *StreamBudget) removeSequence(sequence *SequenceTracker) {
	index := slices.Index(budget.sequences, sequence)
	budget.sequences = slices.Delete(budget.sequences, index, index+1)
}

func (session *SessionReplay) bindStreamBudget(budget *StreamBudget) error {
	if session.isReleased {
		return operationMetadataError("/session", "released session cannot join a stream budget")
	}
	if session.retention.budget == budget {
		return budget.Check()
	}
	budget.constrain(session.limits)
	items, bytes := session.retainedState()
	if err := session.retention.bind(budget, items, bytes); err != nil {
		return err
	}
	// Per-response replays are already counted by the session; their sequence
	// is cleared on input because deduplication belongs to these two lanes.
	budget.sequences = append(budget.sequences, session.clientSequence, session.serverSequence)
	return budget.Check()
}

// --- stream_disposition.go ---

type ProtocolStreamDisposition struct {
	Kind         string `json:"kind" jsonschema:"enum=degrade,enum=reject"`
	Path         string `json:"path"`
	Reason       string `json:"reason"`
	ResponseRule string `json:"responseRule,omitempty"`
}

type streamDispositionOptions struct {
	CoreVersion      int                       `json:"coreVersion"`
	Target           Identity                  `json:"target"`
	EncoderHash      string                    `json:"encoderHash"`
	Disposition      ProtocolStreamDisposition `json:"disposition"`
	ResponseRuleHash string                    `json:"responseRuleHash,omitempty"`
}

func (compiled *Compiled) compileStreamDisposition(declaration ProtocolConversionDefault) (ConversionRule, error) {
	if declaration.Phase != ConversionEvent || declaration.Use != "" || declaration.Recovery != nil || declaration.Steps != nil || declaration.Auxiliary != nil || declaration.Control != nil || declaration.Collection || declaration.FrameUsage {
		return ConversionRule{}, fmt.Errorf("streamDisposition requires a standalone target event rule")
	}
	options := streamDispositionOptions{CoreVersion: compiled.CoreVersion(), Target: compiled.identity,
		EncoderHash: compiled.mappings[EncodeEvent].definitionHash, Disposition: *declaration.StreamDisposition}
	if name := options.Disposition.ResponseRule; name != "" {
		for _, rule := range compiled.packagePlan.conversionDefaults {
			if rule.ID != name {
				continue
			}
			if rule.Phase != ConversionResponse || rule.Action != "core_controls" || rule.Match.Path != "" || rule.Match.Present != nil {
				return ConversionRule{}, fmt.Errorf("streamDisposition responseRule requires a local response control with route conditions only")
			}
			var err error
			options.ResponseRuleHash, err = conversionRuleFingerprint(rule)
			if err != nil {
				return ConversionRule{}, err
			}
		}
		if options.ResponseRuleHash == "" {
			return ConversionRule{}, fmt.Errorf("streamDisposition responseRule %q is not declared", name)
		}
	}
	value, err := EncodeValue(options)
	if err != nil {
		return ConversionRule{}, err
	}
	rule := ConversionRule{ID: declaration.ID, Order: declaration.Order, Enabled: declaration.Enabled, Phase: declaration.Phase, Match: declaration.Match, Action: "stream_disposition", Value: value}
	_, err = compileStreamDispositionOption(rule)
	return rule, err
}

func compileStreamDispositionOption(rule ConversionRule) (conversionOption, error) {
	if rule.Phase != ConversionEvent || rule.Expression != nil || rule.Path != "" || rule.Match.NodeKind != "" || rule.Match.Path != "" || rule.Match.Present != nil {
		return conversionOption{}, fmt.Errorf("stream_disposition requires a complete event declaration and route conditions only")
	}
	var options streamDispositionOptions
	if err := decodeContract(rule.Value.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	disposition := options.Disposition
	if options.CoreVersion != ProtocolCoreVersion || options.Target.DefinitionID == "" || options.EncoderHash == "" || (disposition.Kind != "degrade" && disposition.Kind != "reject") || strings.TrimSpace(disposition.Reason) == "" {
		return conversionOption{}, fmt.Errorf("stream_disposition requires a pinned target, degrade or reject, and a reason")
	}
	if _, err := parsePointer(disposition.Path); err != nil {
		return conversionOption{}, err
	}
	if disposition.ResponseRule == "" && options.ResponseRuleHash != "" || disposition.ResponseRule != "" && (!definitionIdentifier.MatchString(disposition.ResponseRule) || len(options.ResponseRuleHash) != 64 || disposition.Kind != "degrade") {
		return conversionOption{}, fmt.Errorf("stream_disposition responseRule requires a pinned response control and a degrade disposition")
	}
	return conversionOption{raw: rule.Value, value: options}, nil
}

type streamConversionBinding struct {
	conversion *CompiledConversion
	route      ConversionContext
}

// WithConversion binds the host's resolved policy and route to target event
// transactions. Only an actual disposition request requires this binding.
func (options EvaluationContext) WithConversion(conversion *CompiledConversion, route ConversionContext) EvaluationContext {
	options.conversion = &streamConversionBinding{conversion: conversion, route: route}
	return options
}

type streamDispositionRequest struct{ name, path string }

func (expression *expressionOperands) requireStreamDisposition(state evaluation, output plannedOutput) (plannedOutput, error) {
	path, err := readPlannedString(output.output)
	if err != nil {
		return plannedOutput{}, err
	}
	if _, err := parsePointer(path); err != nil {
		return plannedOutput{}, err
	}
	transaction := state.streamTransaction
	request := streamDispositionRequest{name: expression.literalText, path: path}
	for _, previous := range transaction.dispositions {
		if previous == request {
			return plannedLeaf(coreBoolean(true)), nil
		}
	}
	if len(transaction.dispositions) >= state.budget.limits.Mutations {
		return plannedOutput{}, resourceFailure("stream", "dispositions", state.budget.limits.Mutations, len(transaction.dispositions)+1)
	}
	transaction.dispositions = append(transaction.dispositions, request)
	return plannedLeaf(coreBoolean(true)), nil
}

// Resolve only requested rules. Ordinary event conversion never executes these
// declarations, and disabled or replaced defaults cannot authorize a request.
func (transaction *packageStreamTransaction) resolveDispositions() error {
	if transaction == nil || len(transaction.dispositions) == 0 {
		return nil
	}
	binding := transaction.conversion
	compiled := transaction.key.compiled
	for _, request := range transaction.dispositions {
		if binding == nil || binding.conversion == nil {
			return transaction.rejectDisposition(request, "stream layout requires a resolved conversion policy")
		}
		rule, exists := binding.conversion.streamDispositions[request.name]
		if !exists || !rule.Match.matchesRoute(binding.route) {
			return transaction.rejectDisposition(request, "stream disposition is disabled, replaced or does not match the route")
		}
		options := binding.conversion.options[request.name].value.(streamDispositionOptions)
		if options.Target != compiled.identity || binding.route.Target != compiled.identity || options.EncoderHash != compiled.mappings[transaction.key.direction].definitionHash {
			return transaction.rejectDisposition(request, "stream disposition does not match the pinned target mapping")
		}
	}
	conversion := binding.conversion
	var sink *DiagnosticSink
	if transaction.diagnostics != nil {
		sink = &transaction.pendingDiagnostics
	}
	sort.SliceStable(transaction.dispositions, func(i, j int) bool {
		return conversion.streamDispositions[transaction.dispositions[i].name].Order < conversion.streamDispositions[transaction.dispositions[j].name].Order
	})
	for _, request := range transaction.dispositions {
		rule := conversion.streamDispositions[request.name]
		disposition := conversion.options[request.name].value.(streamDispositionOptions).Disposition
		path := request.path
		if path == "" {
			path = disposition.Path
		}
		if err := conversion.controlDiagnostic(rule, binding.route, controlDiagnosticInfo{Kind: disposition.Kind, Path: path}, disposition.Reason, sink); err != nil {
			return err
		}
	}
	transaction.dispositions = nil
	return nil
}

func (transaction *packageStreamTransaction) rejectDisposition(request streamDispositionRequest, reason string) error {
	issue := ConversionIssue{Code: ConversionRejected, Severity: SeverityError, Fidelity: "rejected",
		Protocol: transaction.key.compiled.identity, Direction: transaction.key.direction, Stage: "conversion.event", Path: request.path, RuleID: request.name, Reason: reason}
	if binding := transaction.conversion; binding != nil && binding.conversion != nil {
		issue.PolicyHash = binding.conversion.Hash
		issue.PolicyRevision = binding.conversion.RuleRevisions[request.name]
		issue.Evidence = binding.conversion.Origins[request.name]
	}
	return IssuesError([]ConversionIssue{issue})
}

func (transaction *packageStreamTransaction) commitDiagnostics() {
	for _, issue := range transaction.pendingDiagnostics.Issues() {
		// Paths retained beyond the event must not keep its input buffer alive.
		issue.Path = strings.Clone(issue.Path)
		transaction.diagnostics.Add(issue)
	}
}

// --- stream_json.go ---

func JSONToolSnapshotSuffix(previous, snapshot string) (string, error) {
	if strings.HasPrefix(snapshot, previous) {
		return snapshot[len(previous):], nil
	}
	a, aerr := ParseValue([]byte(previous))
	b, berr := ParseValue([]byte(snapshot))
	if aerr == nil && berr == nil && sameJSONToolTokens(a, b) {
		return "", nil
	}
	return "", streamIssue(UpstreamContractViolation, "snapshot", "JSON tool snapshot changed already forwarded arguments")
}

// Sonic AST iterators retain duplicate properties and their order. Converting
// objects into maps here would discard information already sent downstream.
func sameJSONToolTokens(a, b Value) bool {
	return sameJSONToolNodes(ast.NewRaw(a.raw), ast.NewRaw(b.raw))
}

func sameJSONToolNodes(a, b ast.Node) bool {
	if a.TypeSafe() != b.TypeSafe() {
		return false
	}
	switch a.TypeSafe() {
	case ast.V_OBJECT:
		x, xe := a.Properties()
		y, ye := b.Properties()
		if xe != nil || ye != nil {
			return false
		}
		var left, right ast.Pair
		for {
			lx, ry := x.Next(&left), y.Next(&right)
			if !lx || !ry {
				return lx == ry && a.Check() == nil && b.Check() == nil
			}
			if left.Key != right.Key || !sameJSONToolNodes(left.Value, right.Value) {
				return false
			}
		}
	case ast.V_ARRAY:
		x, xe := a.Values()
		y, ye := b.Values()
		if xe != nil || ye != nil {
			return false
		}
		var left, right ast.Node
		for {
			lx, ry := x.Next(&left), y.Next(&right)
			if !lx || !ry {
				return lx == ry && a.Check() == nil && b.Check() == nil
			}
			if !sameJSONToolNodes(left, right) {
				return false
			}
		}
	case ast.V_STRING:
		left, le := a.Raw()
		right, re := b.Raw()
		var x, y string
		return le == nil && re == nil && sonic.ConfigStd.UnmarshalFromString(left, &x) == nil && sonic.ConfigStd.UnmarshalFromString(right, &y) == nil && x == y
	default:
		left, le := a.InterfaceUseNumber()
		right, re := b.InterfaceUseNumber()
		return le == nil && re == nil && equalJSON(left, right)
	}
}

// --- stream_sequence.go ---

type SequenceTracker = stream.SequenceTracker

// NewSequenceTracker constructs a window using validated stream limits.
func NewSequenceTracker(limits Limits) *SequenceTracker {
	return stream.NewSequenceTracker(limits.StateItems)
}

func acceptEventSequence(tracker *SequenceTracker, event Event) (bool, error) {
	return acceptEventDigest(tracker, event, nil)
}

func acceptEventDigest(tracker *SequenceTracker, event Event, digest *[sha256.Size]byte) (bool, error) {
	if event.Sequence.IsZero() {
		return true, nil
	}
	if digest != nil {
		return acceptWireSequence(tracker, event.Sequence, *digest)
	}
	var sequence int64
	if err := event.Sequence.Decode(&sequence); err != nil || event.Sequence.IsNull() {
		return false, streamIssue(InvalidInput, "/sequence", "event sequence must be an integer")
	}
	value, err := EncodeValue(event)
	if err != nil {
		return false, err
	}
	var canonical any
	if err := value.Decode(&canonical); err != nil {
		return false, err
	}
	value, err = EncodeValue(canonical)
	if err != nil {
		return false, err
	}
	return tracker.AcceptDigest(sequence, sha256.Sum256([]byte(value.JSONString())))
}

func acceptWireSequence(tracker *SequenceTracker, value Value, digest [sha256.Size]byte) (bool, error) {
	var sequence int64
	if err := value.Decode(&sequence); err != nil || value.IsNull() {
		return false, streamIssue(InvalidInput, "/sequence", "event sequence must be an integer")
	}
	return tracker.AcceptDigest(sequence, digest)
}

// --- stream_state.go ---

type streamTool struct {
	callID string
	kind   InputKind
	input  strings.Builder
	text   TextTracker
	isDone bool
}

// StreamState owns bounded item association and append-only validation for a
// single response. Transport adapters decide when an upstream terminal occurs;
// usage is allowed after it, content is not.
type StreamState struct {
	limits     Limits
	tools      map[string]*streamTool
	callIDs    map[string]string
	texts      map[string]*TextTracker
	buffered   int
	isTerminal bool
}

// NewStreamState constructs response state with validated engine limits.
func NewStreamState(limits Limits) (*StreamState, error) {
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	return createStreamState(limits), nil
}

// DefaultStreamState constructs state with the engine's resource defaults.
func DefaultStreamState() *StreamState { return createStreamState(DefaultLimits()) }

func createStreamState(limits Limits) *StreamState {
	return &StreamState{limits: limits, tools: make(map[string]*streamTool), callIDs: make(map[string]string), texts: make(map[string]*TextTracker)}
}

// CheckContent rejects content arriving after a response's terminal boundary.
func (state *StreamState) CheckContent() error {
	if state.isTerminal {
		return streamIssue(UpstreamContractViolation, "event", "content arrived after the response terminal")
	}
	return nil
}

// TrackText applies either a delta or a cumulative snapshot and returns the
// suffix to forward. Memory is bounded by item count, not generated text size.
func (state *StreamState) TrackText(key, text string, isSnapshot bool) (string, error) {
	if err := state.CheckContent(); err != nil {
		return "", err
	}
	tracker := state.texts[key]
	if tracker == nil {
		if err := state.checkItemLimit(); err != nil {
			return "", err
		}
		tracker = &TextTracker{}
		state.texts[key] = tracker
	}
	if isSnapshot {
		return tracker.Snapshot(text)
	}
	tracker.Append(text)
	return text, nil
}

// ObserveTool associates an item with its call identity and input type. Later
// frames may supply a previously absent ID but cannot change an established ID.
func (state *StreamState) ObserveTool(key, callID string, kind InputKind) error {
	if err := state.CheckContent(); err != nil {
		return err
	}
	if previous, exists := state.callIDs[callID]; callID != "" && exists && previous != key {
		return streamIssue(InvalidAssociation, key, "call ID is associated with multiple tool items")
	}
	tool := state.tools[key]
	if tool == nil {
		if err := state.checkItemLimit(); err != nil {
			return err
		}
		tool = &streamTool{kind: kind}
		state.tools[key] = tool
	}
	if tool.kind != kind || (tool.callID != "" && callID != "" && tool.callID != callID) {
		return streamIssue(InvalidAssociation, key, "tool identity or input type changed during a call")
	}
	if callID != "" {
		tool.callID = callID
		state.callIDs[callID] = key
	}
	return nil
}

// AppendTool records an input delta or complete snapshot. JSON arguments are
// validated only on completion; free-text input is never interpreted as JSON.
// Completion releases the retained input and keeps only its digest.
func (state *StreamState) AppendTool(key, input string, isSnapshot, isDone bool) error {
	tool := state.tools[key]
	if tool == nil {
		return streamIssue(InvalidAssociation, key, "tool input has no associated item")
	}
	if tool.isDone {
		if isSnapshot && isDone && len(input) == tool.text.Length() {
			_, err := tool.text.Snapshot(input)
			return err
		}
		return streamIssue(UpstreamContractViolation, key, "tool input arrived after completion")
	}
	if err := state.CheckContent(); err != nil {
		return err
	}
	delta := input
	if isSnapshot {
		var err error
		if tool.kind == JSONInput {
			delta, err = JSONToolSnapshotSuffix(tool.input.String(), input)
			if err == nil {
				tool.text.Append(delta)
			}
		} else {
			delta, err = tool.text.Snapshot(input)
		}
		if err != nil {
			return err
		}
	} else {
		tool.text.Append(delta)
	}
	if tool.kind == JSONInput {
		if state.buffered+len(delta) > state.limits.BufferBytes {
			return streamIssue(LimitExceeded, key, "tool input exceeds the response buffer limit")
		}
		tool.input.WriteString(delta)
		state.buffered += len(delta)
	}
	if isDone {
		return state.finishTool(key, tool)
	}
	return nil
}

// Finish validates pending inputs before accepting a terminal. Calling it
// again is idempotent, including streams with a separate end marker.
func (state *StreamState) Finish() error {
	if state.isTerminal {
		return nil
	}
	if err := state.ValidateComplete(); err != nil {
		return err
	}
	state.isTerminal = true
	return nil
}

// ValidateComplete validates and releases pending inputs before a renderer
// writes success, without preventing it from encoding remaining choice ends.
func (state *StreamState) ValidateComplete() error {
	for key, tool := range state.tools {
		if !tool.isDone {
			if err := state.finishTool(key, tool); err != nil {
				return err
			}
		}
	}
	return nil
}

func (state *StreamState) finishTool(key string, tool *streamTool) error {
	if err := validateCompletedToolInput(key, tool.kind, tool.input.String()); err != nil {
		return err
	}
	state.buffered -= tool.input.Len()
	tool.input.Reset()
	tool.isDone = true
	return nil
}

func (state *StreamState) checkItemLimit() error {
	if len(state.tools)+len(state.texts) >= state.limits.StateItems {
		return streamIssue(LimitExceeded, "items", "response exceeds the stream item limit")
	}
	return nil
}

func validateCompletedToolInput(key string, kind InputKind, input string) error {
	if kind == JSONInput && !jsonutil.Valid([]byte(input)) {
		return streamIssue(UpstreamContractViolation, key, "completed function arguments are missing or invalid JSON")
	}
	return nil
}

// --- stream_text.go ---

type TextTracker = stream.TextTracker

func streamIssue(code IssueCode, path, reason string) error {
	return stream.Issue(code, path, reason)
}

// --- stream_value_ownership.go ---

func hasRetainedStreamValue(output JSONOutput) bool {
	node := output.node
	if node == nil {
		return false
	}
	if node.wasJSONLeaf {
		return true
	}
	for _, field := range node.directFields() {
		if hasRetainedStreamValue(field.value) {
			return true
		}
	}
	for _, item := range node.directItems() {
		if hasRetainedStreamValue(item) {
			return true
		}
	}
	return false
}

func ownStreamValue(state *evaluation, output JSONOutput, retainSource bool) (JSONOutput, error) {
	if err := state.ctx.Err(); err != nil {
		return JSONOutput{}, err
	}
	if output.node == nil {
		if output.IsZero() {
			return JSONOutput{}, fmt.Errorf("absent JSON value requires omission")
		}
		raw := compactObservedWireString(output.value.raw, state.documentTrace, state.engineRegion())
		return JSONLeaf(Value{raw: state.cloneOwnedSpan(raw)}), nil
	}
	node := output.node
	owned := &jsonOutputNode{object: node.object, hasCanonicalKeys: true}
	owned.wasJSONLeaf = true
	if retainSource && node.origin == capturedProvenanceOrigin {
		owned.origin = capturedProvenanceOrigin
	}
	if node.object {
		fields := node.directFields()
		seen := make(map[string]bool, len(fields))
		for _, field := range fields {
			child, err := ownStreamValue(state, field.value, retainSource)
			if err != nil {
				return JSONOutput{}, err
			}
			key := coreJSONKey(field.key)
			owned.hasCanonicalKeys = owned.hasCanonicalKeys && !seen[key]
			seen[key] = true
			owned.appendDirectField(jsonOutputField{key: state.cloneOwnedSpan(key), value: child})
		}
	} else {
		reservePlannedItems(owned, node.itemCount())
		for index := range node.itemCount() {
			child, err := ownStreamValue(state, node.itemAt(index), retainSource)
			if err != nil {
				return JSONOutput{}, err
			}
			owned.appendDirectItem(child)
		}
	}
	return finishCoreOutput(owned), nil
}

func validateRetainedStreamValue(ctx context.Context, output JSONOutput, size int, schema *wireSchemaPlan, path string, limits Limits) error {
	if schema == nil {
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkPlannedOutputLimits(plannedOutput{output: output, bytes: size}, limits, "wire"); err != nil {
		return err
	}
	traversal := wireSchemaTraversal{ctx: ctx}
	accepted, err := acceptRetainedStreamValue(&traversal, schema, output)
	if err != nil {
		return err
	}
	if accepted {
		return ctx.Err()
	}
	value, err := output.Encode(ctx)
	if err != nil {
		return err
	}
	if err := schema.validate(ctx, value, path, limits); err != nil {
		return err
	}
	return locateMappingError(path, fmt.Errorf("retained stream value rejected a value without a matching schema diagnostic"))
}

func acceptRetainedStreamValue(traversal *wireSchemaTraversal, schema *wireSchemaPlan, output JSONOutput) (bool, error) {
	if output.node == nil {
		return schema.acceptsValue(traversal, output.value, newNativeComparisonReader(output.value), nil)
	}
	if output.node.object {
		if schema != nil && schema.kind != AnyType && schema.kind != ObjectType {
			return false, nil
		}
		fields, err := plannedObjectFields(output)
		if err != nil {
			return false, err
		}
		if schema != nil {
			for _, key := range schema.required {
				if err := traversal.advance(); err != nil {
					return false, err
				}
				selected, err := readOutputPointer(output, []string{key}, nil)
				if err != nil || selected.IsZero() {
					return false, err
				}
			}
		}
		for _, field := range fields {
			var child *wireSchemaPlan
			if schema != nil {
				child = schema.property(field.key).shape
				if schema.kind == ObjectType && child == nil && !schema.allowUnknown {
					return false, nil
				}
			}
			if err := traversal.advance(); err != nil {
				return false, err
			}
			if accepted, err := acceptRetainedStreamValue(traversal, child, field.value); !accepted || err != nil {
				return accepted, err
			}
		}
	} else {
		var item *wireSchemaPlan
		if schema != nil {
			if schema.kind != AnyType && schema.kind != ArrayType {
				return false, nil
			}
			item = schema.items
		}
		for index := range output.node.itemCount() {
			if err := traversal.advance(); err != nil {
				return false, err
			}
			if accepted, err := acceptRetainedStreamValue(traversal, item, output.node.itemAt(index)); !accepted || err != nil {
				return accepted, err
			}
		}
	}
	if schema != nil && len(schema.enum) != 0 {
		for _, allowed := range schema.enum {
			if err := traversal.advance(); err != nil {
				return false, err
			}
			if accepted, err := comparePlannedOutputs(output, JSONLeaf(allowed)); accepted || err != nil {
				return accepted, err
			}
		}
		return false, nil
	}
	return true, nil
}
