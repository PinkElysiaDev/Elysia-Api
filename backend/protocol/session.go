package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"
)

// --- session.go ---

type EventOrigin string

const (
	ClientEvent   EventOrigin = "client"
	UpstreamEvent EventOrigin = "upstream"
)

func isSessionControl(kind EventType) bool {
	switch kind {
	case SessionStarted, SessionConfigured, SessionConfigure, InputAppend, InputCommit, ResponseCreate, ResponseCancel, ToolResultSubmitted, SessionClose:
		return true
	}
	return false
}

// SessionPolicy fixes authorization and automatic-response behavior at handshake.
// An absent Model is for offline traces without a handshake, never a route change.
type SessionPolicy struct {
	Model                    Value
	CanGenerateAutomatically bool
}

type sessionTool struct {
	responseID string
	isReady    bool
	hasResult  bool
}

// SessionReplay validates interleaved requests, responses and client tool
// results. It never executes a tool, reconnects a transport or retains media.
type SessionReplay struct {
	retention                streamReservation
	limits                   Limits
	clientTarget             Target
	upstreamTarget           Target
	responses                map[string]*EventReplay
	tools                    map[string]*sessionTool
	clientSequence           *SequenceTracker
	serverSequence           *SequenceTracker
	sessionID                string
	pendingResponses         int
	hasInput                 bool
	isStarted                bool
	isClosed                 bool
	hasFailed                bool
	isReleased               bool
	canGenerateAutomatically bool
	model                    Value
}

// NewSessionReplay constructs one connection's bounded state. Automatic
// server-created responses require an explicit operation declaration (e.g. VAD).
func NewSessionReplay(clientTarget, upstreamTarget Target, limits Limits, policy SessionPolicy) (*SessionReplay, error) {
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	return &SessionReplay{limits: limits, clientTarget: clientTarget, upstreamTarget: upstreamTarget, responses: map[string]*EventReplay{}, tools: map[string]*sessionTool{}, clientSequence: NewSequenceTracker(limits), serverSequence: NewSequenceTracker(limits), canGenerateAutomatically: policy.CanGenerateAutomatically, model: policy.Model}, nil
}

// Consume validates one event before forwarding; false suppresses an identical
// event carrying an explicit sequence number. State belongs to a single loop.
func (session *SessionReplay) Consume(origin EventOrigin, event Event) (bool, error) {
	return session.consumeSlots(origin, sessionEventSlots{kind: event.Type, sessionID: event.SessionID, responseID: event.ResponseID, request: event.Request, item: event.Item, hasControl: event.controlReceipt != nil},
		func(target Target) error { return IssuesError(CheckEvent(event, target, session.limits)) },
		func(tracker *SequenceTracker) (bool, error) { return acceptEventSequence(tracker, event) },
		func(replay *EventReplay) error {
			event.Sequence = Value{}
			_, err := replay.Consume(event)
			return err
		})
}

type sessionEventSlots struct {
	kind                  EventType
	sessionID, responseID Value
	request               *Request
	item                  *Node
	hasControl            bool
}

func (session *SessionReplay) consumeSlots(origin EventOrigin, event sessionEventSlots, check func(Target) error, accept func(*SequenceTracker) (bool, error), consumeResponse func(*EventReplay) error) (bool, error) {
	if session.isReleased {
		return false, streamIssue(InvalidAssociation, "/session", "released session cannot resume")
	}
	if origin != ClientEvent && origin != UpstreamEvent {
		return false, streamIssue(InvalidInput, "/origin", "unknown session lane")
	}
	target := session.upstreamTarget
	if origin == ClientEvent {
		target = session.clientTarget
	}
	if err := check(target); err != nil {
		return false, err
	}

	if !event.sessionID.IsZero() {
		id, err := readString(event.sessionID)
		if err != nil {
			return false, err
		}
		if session.sessionID != "" && id != session.sessionID {
			return false, streamIssue(InvalidAssociation, "/sessionId", "session identity changed")
		}
	}
	tracker := session.serverSequence
	if origin == ClientEvent {
		tracker = session.clientSequence
	}
	accepted, err := accept(tracker)
	if err != nil || !accepted {
		return accepted, err
	}
	if session.isClosed {
		return false, streamIssue(UpstreamContractViolation, "/type", "event arrived after session close")
	}
	if event.kind == ControlUpdated && event.hasControl {
		return true, session.checkBudget()
	}
	if origin == ClientEvent {
		err = session.consumeClient(event)
	} else {
		err = session.consumeUpstream(event, consumeResponse)
	}
	if err != nil {
		return false, err
	}
	return true, session.checkBudget()
}

func (session *SessionReplay) consumeClient(event sessionEventSlots) error {
	switch event.kind {
	case SessionConfigure:
		if event.request == nil {
			return streamIssue(InvalidInput, "/request", "session configuration requires a semantic request")
		}
		if !event.request.Model.IsZero() {
			if !session.model.IsZero() && !equalValues(session.model, event.request.Model) {
				return streamIssue(InvalidAssociation, "/request/model", "session configuration cannot change the authorized model")
			}
			if session.model != event.request.Model {
				session.model = Value{raw: strings.Clone(event.request.Model.raw)}
			}
		}
	case InputAppend, MediaReceived:
		session.hasInput = true
	case InputCommit:
		if !session.hasInput {
			return streamIssue(InvalidAssociation, "/type", "input commit has no preceding input")
		}
		session.hasInput = false
	case ResponseCreate:
		session.pendingResponses++
	case ResponseCancel:
		id, err := readString(event.responseID)
		if err != nil {
			return err
		}
		response, exists := session.responses[id]
		if !exists || response.isTerminal {
			return streamIssue(InvalidAssociation, "/responseId", "cancellation requires an active response")
		}
	case ToolResultSubmitted:
		id, err := readString(event.item.CallID)
		if err != nil {
			return err
		}
		tool := session.tools[id]
		if tool == nil || !tool.isReady || tool.hasResult {
			return streamIssue(InvalidAssociation, "/item/callId", "tool result requires one completed, unanswered upstream call")
		}
		tool.hasResult = true
	case SessionClose:
		session.isClosed = true
	default:
		return streamIssue(UnsupportedCapability, "/type", "client lane does not permit this upstream event")
	}
	return nil
}

func (session *SessionReplay) consumeUpstream(event sessionEventSlots, consumeResponse func(*EventReplay) error) error {
	switch event.kind {
	case SessionStarted:
		if session.isStarted {
			return streamIssue(UpstreamContractViolation, "/type", "session started more than once")
		}
		id, err := readString(event.sessionID)
		if err != nil || id == "" {
			return streamIssue(InvalidAssociation, "/sessionId", "session start requires an identity")
		}
		session.sessionID, session.isStarted = id, true
		return nil
	case OperationFailed:
		if event.responseID.IsZero() {
			session.isClosed = true
			session.hasFailed = true
			return nil
		}
	case SessionClose:
		if err := session.Finish(); err != nil {
			return err
		}
		session.isClosed = true
		return nil
	case SessionConfigured, MediaReceived:
		if !session.isStarted {
			return streamIssue(InvalidAssociation, "/sessionId", "session event preceded session start")
		}
		return nil
	case SessionConfigure, InputAppend, InputCommit, ResponseCreate, ResponseCancel, ToolResultSubmitted:
		return streamIssue(UnsupportedCapability, "/type", "upstream lane does not permit a client command")
	}
	if !session.isStarted {
		return streamIssue(InvalidAssociation, "/sessionId", "response event preceded session start")
	}
	id, err := readString(event.responseID)
	if err != nil || id == "" {
		return streamIssue(InvalidAssociation, "/responseId", "session response events require an identity")
	}
	replay := session.responses[id]
	if event.kind == ResponseStarted {
		if replay != nil {
			return streamIssue(InvalidAssociation, "/responseId", "response identity was reused")
		}
		if session.pendingResponses == 0 && !session.canGenerateAutomatically {
			return streamIssue(UpstreamContractViolation, "/responseId", "unsolicited response requires declared automatic-response support")
		}
		if session.pendingResponses > 0 {
			session.pendingResponses--
		}
		if len(session.responses) >= session.limits.StateItems {
			return streamIssue(LimitExceeded, "/responses", "session response history limit reached")
		}
		replay, err = NewEventReplay(session.upstreamTarget, session.limits)
		if err != nil {
			return err
		}
		session.responses[id] = replay
	}
	if replay == nil {
		return streamIssue(InvalidAssociation, "/responseId", "event has no preceding response start")
	}
	if err := consumeResponse(replay); err != nil {
		return err
	}
	if event.kind == ItemFinished || event.kind == ResponseFinished {
		for _, item := range replay.items {
			if item.kind != ToolCallNode || item.callID == "" {
				continue
			}
			previous := session.tools[item.callID]
			if previous != nil && previous.responseID != id {
				return streamIssue(InvalidAssociation, "/callId", "tool call identity was reused across responses")
			}
			if previous == nil {
				previous = &sessionTool{responseID: id}
				session.tools[item.callID] = previous
			}
			previous.isReady = item.isFinished || event.kind == ResponseFinished
		}
	}
	return nil
}

// SessionResponse records the independently observed outcome of one response.
// An empty terminal means it was interrupted, never implicitly successful.
type SessionResponse struct {
	ID                string
	Terminal          EventType
	TerminalDelivered bool
	Usage             *Usage
}

// Responses snapshots each response once after the transport loop has stopped.
func (session *SessionReplay) Responses() []SessionResponse {
	results := make([]SessionResponse, 0, len(session.responses))
	for _, id := range sortedKeys(session.responses) {
		response := session.responses[id]
		results = append(results, SessionResponse{ID: id, Terminal: response.terminal, Usage: response.Usage()})
	}
	return results
}

func (session *SessionReplay) retainedState() (items, bytes int) {
	items = len(session.responses) + session.pendingResponses
	bytes = len(session.sessionID) + session.model.Len()
	for id, response := range session.responses {
		items += response.retainedItems()
		bytes += len(id) + response.retainedBytes()
	}
	return items, bytes
}

func (session *SessionReplay) checkBudget() error {
	items, buffered := session.retainedState()
	if items > session.limits.StateItems || buffered > session.limits.BufferBytes {
		return streamIssue(LimitExceeded, "/session", "aggregate session state exceeds its configured limit")
	}
	if err := session.retention.check(items, buffered); err != nil {
		return err
	}
	// Tool-result flags share their response item; lane history uses only the
	// remaining capacity beyond each lane's fixed latest-sequence fact.
	available := session.limits.StateItems - items
	session.clientSequence.Trim(max(1, available-max(0, session.serverSequence.Count()-1)+1))
	session.serverSequence.Trim(max(1, available-max(0, session.clientSequence.Count()-1)+1))
	session.retention.commit(items, buffered)
	return nil
}

// Finish rejects an upstream close with incomplete generation. An explicit
// client session-close command is cancellation, never a fabricated success.
func (session *SessionReplay) Finish() error {
	if session.isReleased {
		return streamIssue(InvalidAssociation, "/session", "released session cannot finish")
	}
	if budget := session.retention.budget; budget != nil {
		if err := budget.Check(); err != nil {
			return err
		}
	}
	if session.isClosed {
		return nil
	}
	if !session.isStarted {
		return streamIssue(UpstreamContractViolation, "/sessionId", "connection closed before session start")
	}
	if session.pendingResponses > 0 {
		return streamIssue(UpstreamContractViolation, "/responses", "connection closed with unanswered response requests")
	}
	for id, response := range session.responses {
		if err := response.Finish(); err != nil {
			return fmt.Errorf("response %s: %w", id, err)
		}
	}
	return nil
}

// Release drops response histories and lane state after the owner has taken its
// final accounting snapshots. Returned usage copies remain independent.
func (session *SessionReplay) Release() {
	if budget := session.retention.budget; budget != nil {
		budget.removeSequence(session.clientSequence)
		budget.removeSequence(session.serverSequence)
	}
	session.retention.release()
	for _, response := range session.responses {
		response.Release()
	}
	*session = SessionReplay{isClosed: session.isClosed, hasFailed: session.hasFailed, isReleased: true}
}

// ResponseUsage returns independent per-response snapshots. Keeping them
// separate avoids turning missing counters in one response into session zeros.
func (session *SessionReplay) ResponseUsage() map[string]*Usage {
	usage := make(map[string]*Usage, len(session.responses))
	for id, response := range session.responses {
		usage[id] = response.Usage()
	}
	return usage
}

// --- collected_metadata.go ---

type collectedMetadata struct {
	index         int
	metadata      ResponseMetadata
	deltas        []Value
	bytes         int
	charged       int
	hasArrayItems bool
}

func metadataPosition(items []ResponseMetadata, metadata ResponseMetadata) int {
	for index, current := range items {
		if current.Codec == metadata.Codec && current.Location == metadata.Location && current.Name == metadata.Name {
			return index
		}
	}
	return -1
}

func (collector *ResponseCollector) deferMetadataDelta(key string, event streamItemInput) (bool, error) {
	if event.Type != ItemDelta || event.Item != nil || !event.CallID.IsZero() || len(event.Metadata) == 0 {
		return false, nil
	}
	for _, metadata := range event.Metadata {
		if metadata.Update != "append" || !metadata.References.IsZero() {
			return false, nil
		}
		position := metadataPosition(collector.item(key).Metadata, metadata)
		if position >= 0 {
			if err := checkMetadataAppend(collector.item(key).Metadata[position], metadata); err != nil {
				return false, err
			}
			// A pending batch holds immutable fragments. Its initial snapshot
			// already passed the same shape check before the batch was created.
			if pending := collector.pendingMetadata(key, position); pending != nil && len(pending.deltas) != 0 {
				continue
			}
		}
	}
	for _, metadata := range event.Metadata {
		if err := collector.appendMetadataDelta(key, metadata); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (collector *ResponseCollector) pendingMetadata(key string, position int) *collectedMetadata {
	for _, pending := range collector.metadataDeltas[key] {
		if pending.index == position {
			return pending
		}
	}
	return nil
}

func (collector *ResponseCollector) appendMetadataDelta(key string, metadata ResponseMetadata) error {
	item := collector.item(key)
	position := metadataPosition(item.Metadata, metadata)
	if position < 0 {
		metadata.Update = ""
		item.Metadata = append(item.Metadata, metadata)
		return collector.accountItemMetadata(key, *item)
	}
	// Bound retained fragments independently. Materialization preserves the
	// snapshot instead of rejecting solely because it arrived in many frames.
	if collector.metadataItems+collector.retainedItems() >= collector.replay.limits.StateItems || metadata.Value.Len() > collector.limit-collector.metadataBytes {
		collector.materializeMetadata()
	}
	if metadata.Value.Len() > collector.limit {
		return streamIssue(LimitExceeded, metadata.Path, "metadata delta exceeds the collection limit")
	}
	pending := collector.pendingMetadata(key, position)
	if pending == nil {
		if collector.metadataDeltas == nil {
			collector.metadataDeltas = make(map[string][]*collectedMetadata)
		}
		pending = &collectedMetadata{index: position, hasArrayItems: hasMetadataArrayItems(item.Metadata[position].Value)}
		collector.metadataDeltas[key] = append(collector.metadataDeltas[key], pending)
	}
	previous := item.Metadata[position]
	if len(pending.deltas) != 0 {
		previous = pending.metadata
	}
	meter := typedMeter{limits: collector.replay.limits}
	if !meter.raw(metadata.Value.raw) {
		return streamIssue(LimitExceeded, metadata.Path, "metadata delta exceeds the collection limit")
	}
	charge := meter.bytes - 2 // The array brackets belong to the existing snapshot.
	hasItems := hasMetadataArrayItems(metadata.Value)
	if hasItems && pending.hasArrayItems {
		charge++
	}
	pending.hasArrayItems = pending.hasArrayItems || hasItems
	charge += jsonStringBytes(metadata.Path) + jsonStringBytes(metadata.SourceCodec) - jsonStringBytes(previous.Path) - jsonStringBytes(previous.SourceCodec)
	if charge > collector.limit-collector.bytes-collector.replay.retainedBytes() {
		return streamIssue(LimitExceeded, metadata.Path, "appended metadata exceeds the collection limit")
	}
	collector.bytes += charge
	pending.charged += charge
	pending.metadata = metadata
	pending.deltas = append(pending.deltas, metadata.Value)
	pending.bytes += metadata.Value.Len()
	collector.metadataItems++
	collector.metadataBytes += metadata.Value.Len()
	return nil
}

func (collector *ResponseCollector) materializeItemMetadata(key string) {
	item := collector.item(key)
	for _, pending := range collector.metadataDeltas[key] {
		if len(pending.deltas) == 0 {
			continue
		}
		metadata := pending.metadata
		// Only validated array fragments enter the batch; materialization cannot
		// introduce a different metadata shape.
		metadata.Value, _ = mergeArrayDeltas(item.Metadata[pending.index].Value, pending.deltas)
		metadata.Update = ""
		item.Metadata = mergeNodeMetadata(item.Metadata, []ResponseMetadata{metadata})
		// Transfer the already charged fragments to this item's snapshot ledger.
		// A later metadata replacement recomputes its exact encoded size once.
		collector.metadata[key] += pending.charged
		collector.metadataItems -= len(pending.deltas)
		collector.metadataBytes -= pending.bytes
	}
	delete(collector.metadataDeltas, key)
}

func (collector *ResponseCollector) materializeMetadata() {
	for key := range collector.metadataDeltas {
		collector.materializeItemMetadata(key)
	}
}

func (collector *ResponseCollector) mergeEventMetadata(key string, event streamItemInput) error {
	item := collector.item(key)
	for _, metadata := range event.Metadata {
		if metadata.Update == "append" {
			position := metadataPosition(item.Metadata, metadata)
			if position >= 0 {
				merged, err := appendMetadata(item.Metadata[position], metadata)
				if err != nil {
					return fmt.Errorf("merge item metadata: %w", err)
				}
				metadata = merged
			}
			metadata.Update = ""
		}
		item.Metadata = mergeNodeMetadata(item.Metadata, []ResponseMetadata{metadata})
	}
	return nil
}

func checkMetadataAppend(previous, update ResponseMetadata) error {
	if previous.Meaning != update.Meaning || previous.References.IsZero() != update.References.IsZero() {
		return streamIssue(InvalidInput, update.Path, "metadata append cannot change its declared meaning or reference ownership")
	}
	if !previous.Value.IsArray() {
		return streamIssue(InvalidInput, update.Path, "array metadata cannot append to a non-array snapshot")
	}
	return nil
}

func appendMetadata(previous, update ResponseMetadata) (ResponseMetadata, error) {
	if err := checkMetadataAppend(previous, update); err != nil {
		return ResponseMetadata{}, err
	}
	for _, field := range []struct {
		previous Value
		value    *Value
	}{{previous.Value, &update.Value}, {previous.References, &update.References}} {
		if field.value.IsZero() {
			continue
		}
		merged, err := mergeArrayDeltas(field.previous, []Value{*field.value})
		if err != nil {
			return ResponseMetadata{}, err
		}
		*field.value = merged
	}
	return update, nil
}

func hasMetadataArrayItems(value Value) bool {
	start := skipJSONSpace(value.raw, 0)
	return value.raw[skipJSONSpace(value.raw, start+1)] != ']'
}

// --- collected_retention.go ---

func (collector *ResponseCollector) setResponse(response Response, isSnapshot bool) error {
	header := response
	header.Content, header.Usage = nil, nil
	// The schema and compiled protocol identity are fixed shared slots, not
	// dynamic response state. Meter semantic structure with its existing shape
	// limits, then apply the original byte budget to the retained fields.
	header.SchemaVersion, header.Source = ProtocolCoreVersion, collector.replay.target.Protocol
	size, err := measureSemanticValue(&header, semanticLimits(collector.replay.limits))
	if err != nil {
		return err
	}
	headerBytes := size.bytes - collector.headerBaseBytes
	retained := collector.bytes - collector.headerBytes + headerBytes
	snapshotItems := collector.snapshotItems
	if isSnapshot {
		response.Usage = nil // Replay owns the merged usage until Finish copies it.
		complete, err := measureSemanticValue(&response, collector.replay.limits)
		if err != nil {
			return err
		}
		retained = complete.bytes + collector.unmappedBytes + collector.proofBytes
		snapshotItems = countCollectedNodes(response.Content)
		if collector.replay.isTerminal {
			// The terminal was compared with the streamed content. Its nodes
			// replace that content; only additional containers need a new item.
			snapshotItems = max(0, snapshotItems-len(collector.replay.items)-collector.replay.embeddedItems)
		}
	}
	if err := collector.checkRetainedBytes(retained); err != nil {
		return err
	}
	additional := snapshotItems - collector.snapshotItems + len(response.Metadata) + len(response.Attributes) - len(collector.response.Metadata) - len(collector.response.Attributes)
	if isSnapshot {
		additional -= collector.usageItems
	}
	if err := collector.reserveItems(additional); err != nil {
		return err
	}
	if !isSnapshot {
		retained = collector.bytes - collector.headerBytes + headerBytes
	} else {
		collector.usageBytes, collector.usageItems = 0, 0
	}
	collector.bytes, collector.headerBytes, collector.snapshotItems = retained, headerBytes, snapshotItems
	collector.response = response
	return nil
}

func countCollectedNodes(nodes []Node) int {
	count := len(nodes)
	for _, node := range nodes {
		count += countCollectedNodes(node.Children) + countCollectedNodes(node.ReasoningContent)
	}
	return count
}

func (collector *ResponseCollector) retainedItems() int {
	return collector.replay.retainedItems() + collector.snapshotItems + len(collector.response.Metadata) + len(collector.response.Attributes) + len(collector.unmapped) + collector.usageItems
}

func (collector *ResponseCollector) reserveItems(additional int) error {
	items := collector.retainedItems() + additional
	if items > collector.replay.limits.StateItems {
		return streamIssue(LimitExceeded, "/response", "collected content and metadata exceed the item limit")
	}
	if items+collector.metadataItems > collector.replay.limits.StateItems {
		collector.materializeMetadata()
	}
	collector.replay.sequence.Trim(max(1, collector.replay.limits.StateItems-items-collector.metadataItems+1))
	return nil
}

func (collector *ResponseCollector) checkRetention() error {
	if err := collector.reserveItems(0); err != nil {
		return err
	}
	if err := collector.checkRetainedBytes(collector.bytes); err != nil {
		return err
	}
	if collector.retention.budget != nil {
		collector.retention.commit(collector.ownedItems(), collector.bytes)
	}
	return nil
}

func (collector *ResponseCollector) checkRetainedBytes(bytes int) error {
	return collector.checkRetainedState(collector.ownedItems(), bytes)
}

func (collector *ResponseCollector) checkRetainedState(items, bytes int) error {
	if bytes+collector.replay.retainedBytes() > collector.limit {
		return streamIssue(LimitExceeded, "/response", "collected response and replay state exceed buffer limit")
	}
	if collector.retention.budget != nil {
		return collector.retention.check(items, bytes)
	}
	return nil
}

func (collector *ResponseCollector) collectUsage() error {
	items := 0
	if collector.replay.usage != nil {
		items = len(collector.replay.usage.Details)
	}
	additional := items - collector.usageItems
	if err := collector.reserveItems(additional); err != nil {
		return err
	}
	bytes := collector.bytes - collector.usageBytes + collector.replay.usageBytes
	if err := collector.checkRetainedState(collector.ownedItems()+additional, bytes); err != nil {
		return err
	}
	collector.response.Usage = collector.replay.Usage()
	collector.usageBytes, collector.usageItems = collector.replay.usageBytes, items
	collector.bytes = bytes
	collector.retention.commit(collector.ownedItems(), bytes)
	return nil
}

// --- collected_server_tool.go ---

func (collector *ResponseCollector) collectServerTool(key string, event streamItemInput) (NodeKind, string, error) {
	if event.Type == ItemDelta && event.Item != nil {
		return collector.updateServerToolHeader(key, event.Item)
	}
	buffer := collector.texts[key]
	previousBytes := 0
	if buffer != nil {
		previousBytes = buffer.Len()
	}
	isSnapshot, isFinished := event.Type != ItemDelta, event.Type == ItemFinished
	var snapshot Node
	if event.Item != nil {
		snapshot = *event.Item
	} else {
		snapshot = *collector.item(key)
	}
	value := event.Delta
	if isSnapshot {
		value = Value{}
		if snapshot.Input != nil && snapshot.Input.Kind == TextInput {
			value = snapshot.Input.Value
		}
	}
	hasInput := !value.IsZero() || buffer != nil
	var delta string
	if !value.IsZero() {
		text, err := readString(value)
		if err != nil {
			return "", "", err
		}
		delta = text
		if isSnapshot {
			delta = text[previousBytes:] // Replay verified this snapshot's prefix.
		}
	}
	nextBytes := previousBytes + len(delta)
	if snapshot.Input != nil && snapshot.Input.Kind == TextInput {
		input := *snapshot.Input
		snapshot.Input = &input
		if isFinished && event.Item == nil && buffer != nil {
			input.Value = StringValue(buffer.String())
		} else if !isFinished && hasInput {
			input.Value = Value{}
		}
	}
	if isFinished {
		nextBytes = 0
	}
	metadataBytes := collector.metadata[key]
	if isSnapshot {
		size, err := measureSemanticValue(&snapshot, collector.replay.limits)
		if err != nil {
			return "", "", err
		}
		metadataBytes = size.bytes
	}
	retained := collector.bytes - collector.metadata[key] - previousBytes + metadataBytes + nextBytes
	if retained > collector.limit {
		return "", "", streamIssue(LimitExceeded, "/item", "server execution snapshot exceeds the response buffer limit")
	}
	if isSnapshot {
		owned := cloneServerTool(&snapshot)
		if event.Type == ItemStarted {
			collector.registerItem(key, event, owned)
		} else {
			*collector.item(key) = owned
		}
		collector.metadata[key] = metadataBytes
	}
	if isFinished {
		delete(collector.texts, key)
	} else if hasInput {
		if buffer == nil {
			buffer = &collectedText{}
			collector.texts[key] = buffer
		}
		buffer.WriteString(delta)
		buffer.dirty = true
	}
	collector.bytes, collector.hasServerTools = retained, true
	return ServerToolNode, "", nil
}

func (collector *ResponseCollector) updateServerToolHeader(key string, header *Node) (NodeKind, string, error) {
	item := collector.item(key)
	before := Node{Kind: item.Kind, ID: item.ID, Name: item.Name, Status: item.Status, Source: item.Source}
	after := before
	if !header.ID.IsZero() && item.ID.IsZero() {
		after.ID = Value{raw: strings.Clone(header.ID.raw)}
	}
	if after.Status != header.Status {
		after.Status = Value{raw: strings.Clone(header.Status.raw)}
	}
	if header.Source != nil {
		source := *header.Source
		after.Source = &source
	}
	// Progress owns only a small header; accumulated input and immutable media
	// remain with the existing item and are neither rescanned nor copied.
	previous, err := measureSemanticValue(&before, collector.replay.limits)
	if err != nil {
		return "", "", err
	}
	next, err := measureSemanticValue(&after, collector.replay.limits)
	if err != nil {
		return "", "", err
	}
	difference := next.bytes - previous.bytes
	if collector.bytes+difference > collector.limit {
		return "", "", streamIssue(LimitExceeded, "/item", "server progress exceeds the response buffer limit")
	}
	item.ID, item.Status, item.Source = after.ID, after.Status, after.Source
	collector.bytes += difference
	collector.metadata[key] += difference
	return ServerToolNode, "", nil
}

func cloneServerTool(node *Node) Node {
	// Native, source, maps and slices own their mutable headers. Immutable
	// Value bytes remain shared, including media retained by the live snapshot.
	return *cloneSemantic(reflect.ValueOf(node), typedLimitPlans[reflect.TypeFor[*Node]()]).Interface().(*Node)
}

func (collector *ResponseCollector) ownServerResponseContent() {
	if collector.hasServerTools || len(collector.items) == 0 && hasServerContent(collector.response.Content) {
		collector.response.Content, _ = ownServerContent(collector.response.Content)
		collector.hasServerTools = true
	}
}

func hasServerContent(nodes []Node) bool {
	for _, node := range nodes {
		if node.Kind == ServerToolNode || hasServerContent(node.Children) {
			return true
		}
	}
	return false
}

// Copy only paths containing server snapshots; existing content retains its
// established collection boundary, while new mutable artifact containers own
// their headers without copying immutable media bytes.
func ownServerContent(nodes []Node) ([]Node, bool) {
	var result []Node
	for index, node := range nodes {
		if node.Kind == ServerToolNode {
			node = cloneServerTool(&node)
		} else if children, changed := ownServerContent(node.Children); changed {
			node.Children = children
		} else {
			continue
		}
		if result == nil {
			result = append([]Node(nil), nodes...)
		}
		result[index] = node
	}
	if result == nil {
		return nodes, false
	}
	return result, true
}

// --- job.go ---

var (
	ErrJobNotFound         = errors.New("generation job not found")
	ErrJobConflict         = errors.New("generation job changed")
	ErrIdempotencyConflict = errors.New("idempotency key was used for a different generation request")
)

const (
	TaskOperationFailed     IssueCode = "task_operation_failed"
	TaskSubmissionUncertain IssueCode = "task_submission_uncertain"
)

// JobPhase records gateway work independently from the provider's task status.
type JobPhase string

const (
	JobSubmitting     JobPhase = "submitting"
	JobUncertain      JobPhase = "uncertain"
	JobPolling        JobPhase = "polling"
	JobFetchingResult JobPhase = "fetching_result"
	JobTerminal       JobPhase = "terminal"
)

// GenerationJob persists identities and operational state, never credentials or
// submitted prompts. The result is operational data required by the result API;
// the repository applies the store's encryption policy to that payload.
type GenerationJob struct {
	Task              Task              `json:"task"`
	OwnerHash         string            `json:"ownerHash"`
	GroupID           string            `json:"groupId"`
	IngressID         string            `json:"ingressId"`
	IngressRevision   string            `json:"ingressRevision"`
	IngressOperation  string            `json:"ingressOperation"`
	GroupName         string            `json:"groupName"`
	UpstreamRevision  string            `json:"upstreamRevision"`
	SourceAccount     string            `json:"sourceAccount"`
	SourceBaseHash    string            `json:"sourceBaseHash"`
	ModelID           string            `json:"modelId"`
	Model             string            `json:"model"`
	Operation         string            `json:"operation"`
	Binding           Binding           `json:"binding"`
	RequestHash       string            `json:"requestHash"`
	DeduplicationHash string            `json:"deduplicationHash"`
	Phase             JobPhase          `json:"phase"`
	Revision          int64             `json:"revision"`
	CreatedAt         time.Time         `json:"createdAt"`
	UpdatedAt         time.Time         `json:"updatedAt"`
	NextAttempt       time.Time         `json:"nextAttempt"`
	LeaseUntil        time.Time         `json:"leaseUntil"`
	IsCancelRequested bool              `json:"cancelRequested"`
	Usage             *Usage            `json:"usage,omitempty"`
	Issues            []ConversionIssue `json:"issues,omitempty"`
	ProviderError     Value             `json:"providerError,omitzero"`
}

// JobUpdate is a decoded provider status. Completion can precede result fetch.
type JobUpdate struct {
	UpstreamID Value      `json:"id,omitzero"`
	Status     TaskStatus `json:"status"`
	Usage      *Usage     `json:"usage,omitempty"`
	Error      Value      `json:"error,omitzero"`
}

// JobRepository owns atomic reservation, leases, compare-and-swap transitions,
// and a durable settlement outbox. A terminal transition enqueues at most one
// settlement in the same transaction as the job update.
type JobRepository interface {
	CreateGenerationJob(context.Context, GenerationJob) (GenerationJob, bool, error)
	ReadGenerationJob(context.Context, string) (GenerationJob, error)
	UpdateGenerationJob(context.Context, GenerationJob, int64) (GenerationJob, error)
	ClaimGenerationJobs(context.Context, time.Time, time.Duration, int) ([]GenerationJob, error)
	PendingJobSettlements(context.Context, int) ([]GenerationJob, error)
	AcknowledgeJobSettlement(context.Context, string) error
}

// JobExecutor resolves the recorded account and immutable protocol revisions.
// Submit is called once for a newly reserved job; recovery only polls/fetches.
type JobExecutor interface {
	Submit(context.Context, GenerationJob, *Request) (JobUpdate, error)
	Poll(context.Context, GenerationJob) (JobUpdate, error)
	Result(context.Context, GenerationJob) (*Response, error)
	Cancel(context.Context, GenerationJob) (JobUpdate, error)
}

// JobSettlementWriter must be idempotent by Task.SettlementID. A crash between
// delivery and outbox acknowledgement may deliver the same snapshot again.
type JobSettlementWriter interface {
	SettleJob(context.Context, GenerationJob) error
}

// JobRequestDigest compares semantic submissions without persisting prompts.
func JobRequestDigest(request *Request) (string, error) {
	value, err := EncodeValue(request)
	if err != nil {
		return "", err
	}
	canonical, err := canonicalJobField(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

func canonicalJobField(value Value) (Value, error) {
	var object any
	if err := value.Decode(&object); err != nil {
		return Value{}, err
	}
	return EncodeValue(object)
}

// jobHashSeparator joins hash components. NUL cannot appear in the owner,
// ingress or caller key, so ("ab","c") and ("a","bc") never collide.
const jobHashSeparator = "\x00"

// JobDeduplicationHash scopes caller idempotency keys to an owner and ingress.
// Without a caller key the generated job ID is unique for that submission.
func JobDeduplicationHash(owner, ingress, key, id string) string {
	if key == "" {
		key = id
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{owner, ingress, key}, jobHashSeparator)))
	return hex.EncodeToString(sum[:])
}

// CheckNewJob validates the durable reservation before external submission.
func CheckNewJob(job GenerationJob) error {
	if job.Task.ID == "" || job.Task.SettlementID == "" || job.Task.ModelSourceID == "" || job.Task.Protocol.DefinitionID == "" || job.OwnerHash == "" || job.GroupID == "" || job.IngressID == "" || job.IngressRevision == "" || job.UpstreamRevision == "" || job.SourceAccount == "" || job.SourceBaseHash == "" || job.Model == "" || job.Operation == "" || job.RequestHash == "" || job.DeduplicationHash == "" {
		return fmt.Errorf("job requires pinned protocol, owner, account, model and request identities")
	}
	if job.Task.Status != TaskSubmitting || job.Phase != JobSubmitting || !job.Task.UpstreamID.IsZero() || job.Task.Result != nil || job.Revision != 1 || job.CreatedAt.IsZero() || !job.LeaseUntil.After(job.CreatedAt) {
		return fmt.Errorf("new job must reserve one submitting operation with a lease")
	}
	return nil
}

func applyJobUpdate(job *GenerationJob, update JobUpdate) error {
	next := *job
	if err := applyAcceptedJobUpdate(&next, update); err != nil {
		return err
	}
	*job = next
	return nil
}

func applyAcceptedJobUpdate(job *GenerationJob, update JobUpdate) error {
	if !update.UpstreamID.IsZero() {
		id, err := readString(update.UpstreamID)
		if err != nil || id == "" {
			return streamIssue(UpstreamContractViolation, "/task/upstreamId", "upstream job identity must be a nonempty string")
		}
		if !job.Task.UpstreamID.IsZero() && !equalValues(job.Task.UpstreamID, update.UpstreamID) {
			return streamIssue(InvalidAssociation, "/task/upstreamId", "upstream job identity changed")
		}
		job.Task.UpstreamID = update.UpstreamID
	}
	if job.Task.UpstreamID.IsZero() {
		return streamIssue(UpstreamContractViolation, "/task/upstreamId", "accepted job has no upstream identity")
	}
	if job.Task.Status == TaskRunning && update.Status == TaskQueued {
		return streamIssue(UpstreamContractViolation, "/task/status", "job moved backwards from running to queued")
	}
	switch update.Status {
	case TaskQueued, TaskRunning:
		job.Phase = JobPolling
	case TaskCompleted:
		job.Phase = JobFetchingResult
	case TaskFailed, TaskCancelled:
		job.Phase = JobTerminal
	default:
		return streamIssue(UpstreamContractViolation, "/task/status", "provider returned an unsupported task status")
	}
	job.Task.Status = update.Status
	if !update.Error.IsZero() {
		job.ProviderError = update.Error
	}
	job.Usage = MergeUsage(job.Usage, update.Usage)
	return nil
}

// --- job_coordinator.go ---

const (
	DefaultJobPollInterval     = time.Second
	DefaultJobOperationTimeout = 30 * time.Second
	DefaultJobCommitTimeout    = 5 * time.Second
	DefaultJobLease            = DefaultJobOperationTimeout + 2*DefaultJobCommitTimeout
	DefaultJobBatchSize        = 16
	JobMutationAttempts        = 3
)

// JobCoordinator owns durable transitions; it never replays a generation submit
// after an uncertain result. Operator/client retries retrieve the reserved job.
type JobCoordinator struct {
	repository       JobRepository
	executor         JobExecutor
	settlements      JobSettlementWriter
	pollInterval     time.Duration
	operationTimeout time.Duration
	lease            time.Duration
}

// NewJobCoordinator binds shared persistence, provider I/O and usage delivery.
func NewJobCoordinator(repository JobRepository, executor JobExecutor, settlements JobSettlementWriter) (*JobCoordinator, error) {
	if repository == nil || executor == nil || settlements == nil {
		return nil, fmt.Errorf("job repository, executor and settlement writer are required")
	}
	return &JobCoordinator{repository: repository, executor: executor, settlements: settlements, pollInterval: DefaultJobPollInterval, operationTimeout: DefaultJobOperationTimeout, lease: DefaultJobLease}, nil
}

// Submit reserves an identity before I/O. The returned boolean says whether a
// new upstream submission occurred, allowing callers to avoid duplicate usage.
func (coordinator *JobCoordinator) Submit(ctx context.Context, job GenerationJob, request *Request) (GenerationJob, bool, error) {
	return coordinator.submit(ctx, job, func() (string, error) { return JobRequestDigest(request) }, func(ctx context.Context, reserved GenerationJob) (JobUpdate, error) {
		return coordinator.executor.Submit(ctx, reserved, request)
	})
}

// SubmitPrepared reserves a typed request before invoking an operation-specific
// sender with the reserved metadata. The sender runs only for a new reservation.
func (coordinator *JobCoordinator) SubmitPrepared(ctx context.Context, job GenerationJob, request *Request, execute func(context.Context, GenerationJob) (JobUpdate, error)) (GenerationJob, bool, error) {
	return coordinator.submit(ctx, job, func() (string, error) { return JobRequestDigest(request) }, execute)
}

func (coordinator *JobCoordinator) submit(ctx context.Context, job GenerationJob, digestRequest func() (string, error), execute func(context.Context, GenerationJob) (JobUpdate, error)) (GenerationJob, bool, error) {
	if err := ctx.Err(); err != nil {
		return GenerationJob{}, false, err
	}
	now := time.Now().UTC()
	job.Task.Status, job.Phase, job.Revision = TaskSubmitting, JobSubmitting, 1
	job.CreatedAt, job.UpdatedAt, job.LeaseUntil = now, now, now.Add(coordinator.lease)
	digest, err := digestRequest()
	if err != nil {
		return GenerationJob{}, false, err
	}
	job.RequestHash = digest
	if err := CheckNewJob(job); err != nil {
		return GenerationJob{}, false, err
	}
	reserved, isNew, err := coordinator.repository.CreateGenerationJob(ctx, job)
	if err != nil {
		return GenerationJob{}, false, err
	}
	if !isNew {
		if reserved.RequestHash != job.RequestHash {
			return reserved, false, ErrIdempotencyConflict
		}
		return reserved, false, nil
	}
	deadline, stop := context.WithTimeout(ctx, coordinator.operationTimeout)
	update, operationErr := execute(deadline, reserved)
	stop()
	if operationErr == nil {
		operationErr = applyJobUpdate(&reserved, update)
	}
	if operationErr != nil {
		reserved.Phase, reserved.Task.Status = JobUncertain, TaskUncertain
		reserved.Issues = jobIssues(reserved, "submit", operationErr)
	}
	updated, err := coordinator.commit(ctx, reserved)
	if err != nil {
		return reserved, true, err
	}
	return updated, true, operationErr
}

// Read returns only jobs belonging to the authenticated owner. Gateway group
// authorization remains a separate check because access may change over time.
func (coordinator *JobCoordinator) Read(ctx context.Context, id, owner string) (GenerationJob, error) {
	job, err := coordinator.repository.ReadGenerationJob(ctx, id)
	if err != nil {
		return job, err
	}
	if job.OwnerHash != owner {
		return GenerationJob{}, ErrJobNotFound
	}
	return job, nil
}

// RequestCancel records intent without claiming the provider acknowledged it.
// Polling/recovery performs the declared cancel operation with the pinned ID.
func (coordinator *JobCoordinator) RequestCancel(ctx context.Context, id, owner string) (GenerationJob, error) {
	for range JobMutationAttempts {
		job, err := coordinator.Read(ctx, id, owner)
		if err != nil {
			return job, err
		}
		if job.Phase == JobTerminal || job.IsCancelRequested {
			return job, nil
		}
		if !job.Task.CanCancel || job.Task.UpstreamID.IsZero() {
			return job, streamIssue(UnsupportedCapability, "/task/cancel", "job has no cancellable upstream identity")
		}
		job.IsCancelRequested = true
		job.UpdatedAt = time.Now().UTC()
		updated, err := coordinator.repository.UpdateGenerationJob(ctx, job, job.Revision)
		if !errors.Is(err, ErrJobConflict) {
			return updated, err
		}
	}
	return GenerationJob{}, ErrJobConflict
}

// Tick processes a bounded leased batch and then drains the settlement outbox.
// A submitting lease abandoned by a crash becomes uncertain, never resubmitted.
func (coordinator *JobCoordinator) Tick(ctx context.Context) error {
	var failures []error
	for range DefaultJobBatchSize {
		jobs, err := coordinator.repository.ClaimGenerationJobs(ctx, time.Now().UTC(), coordinator.lease, 1)
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			break
		}
		if err := coordinator.process(ctx, jobs[0]); err != nil {
			failures = append(failures, err)
		}
	}
	pending, err := coordinator.repository.PendingJobSettlements(ctx, DefaultJobBatchSize)
	if err != nil {
		failures = append(failures, err)
	}
	for _, job := range pending {
		job = classifyJobResult(job)
		if err := coordinator.settlements.SettleJob(ctx, job); err != nil {
			failures = append(failures, err)
			continue
		}
		if err := coordinator.repository.AcknowledgeJobSettlement(ctx, job.Task.ID); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Run resumes pending polling, result retrieval and settlement after restart.
// onError reports infrastructure failures without changing provider task status.
func (coordinator *JobCoordinator) Run(ctx context.Context, onError func(error)) {
	ticker := time.NewTicker(coordinator.pollInterval)
	defer ticker.Stop()
	for {
		if err := coordinator.Tick(ctx); err != nil && ctx.Err() == nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (coordinator *JobCoordinator) process(ctx context.Context, job GenerationJob) error {
	if job.Phase == JobSubmitting {
		job.Phase, job.Task.Status = JobUncertain, TaskUncertain
		job.Issues = jobIssues(job, "recover", fmt.Errorf("submission lease expired before its outcome was persisted; no automatic resubmission"))
		_, err := coordinator.commit(ctx, job)
		return err
	}
	deadline, stop := context.WithTimeout(ctx, coordinator.operationTimeout)
	defer stop()
	stage := "poll"
	var operationErr error
	var update JobUpdate
	switch {
	case job.IsCancelRequested:
		stage = "cancel"
		update, operationErr = coordinator.executor.Cancel(deadline, job)
		if operationErr == nil {
			operationErr = applyJobUpdate(&job, update)
		}
		if operationErr == nil {
			job.IsCancelRequested = false
		}
	case job.Phase == JobFetchingResult:
		stage = "result"
		var response *Response
		response, operationErr = coordinator.executor.Result(deadline, job)
		if operationErr == nil && response == nil {
			operationErr = streamIssue(UpstreamContractViolation, "/task/result", "completed task returned no result")
		}
		if operationErr == nil {
			job.Task.Result = response
			job.Usage = MergeUsage(job.Usage, response.Usage)
			job.Phase = JobTerminal
			job = classifyJobResult(job)
			operationErr = CheckGenerationOutcome(response)
		}
	case job.Phase == JobPolling:
		update, operationErr = coordinator.executor.Poll(deadline, job)
		if operationErr == nil {
			operationErr = applyJobUpdate(&job, update)
		}
	default:
		return fmt.Errorf("claimed job has unsupported phase %q", job.Phase)
	}
	job.Issues = nil
	if operationErr != nil {
		job.Issues = jobIssues(job, stage, operationErr)
	}
	_, err := coordinator.commit(ctx, job)
	return err
}

// classifyJobResult assigns the terminal status before committing a result.
func classifyJobResult(job GenerationJob) GenerationJob {
	if job.Phase != JobTerminal || job.Task.Status != TaskCompleted || job.Task.Result == nil {
		return job
	}
	response := job.Task.Result
	if err := CheckGenerationOutcome(response); err != nil {
		job.Task.Status = TaskFailed
		if response.Status.IsString("cancelled") || response.Status.IsString("canceled") {
			job.Task.Status = TaskCancelled
		}
		job.ProviderError = response.Error
		job.Issues = jobIssues(job, "result", err)
	}
	return job
}

func (coordinator *JobCoordinator) commit(ctx context.Context, job GenerationJob) (GenerationJob, error) {
	lease := job.LeaseUntil
	job.UpdatedAt = time.Now().UTC()
	job.LeaseUntil = time.Time{}
	job.NextAttempt = job.UpdatedAt.Add(coordinator.pollInterval)
	deadline, stop := context.WithTimeout(context.WithoutCancel(ctx), DefaultJobCommitTimeout)
	defer stop()
	updated, err := coordinator.repository.UpdateGenerationJob(deadline, job, job.Revision)
	if !errors.Is(err, ErrJobConflict) {
		return updated, err
	}
	current, readErr := coordinator.repository.ReadGenerationJob(deadline, job.Task.ID)
	if readErr != nil {
		return job, readErr
	}
	// A cancellation may race a leased poll/result operation. Rebase only the
	// one cancellation mutation on that exact lease; never overwrite new work.
	if current.Revision != job.Revision+1 || !current.IsCancelRequested || !current.LeaseUntil.Equal(lease) {
		return job, err
	}
	job.IsCancelRequested = job.Phase != JobTerminal
	return coordinator.repository.UpdateGenerationJob(deadline, job, current.Revision)
}

func jobIssues(job GenerationJob, stage string, err error) []ConversionIssue {
	var conversion *ConversionError
	if errors.As(err, &conversion) {
		return append([]ConversionIssue(nil), conversion.Issues...)
	}
	code := TaskOperationFailed
	if stage == "submit" || stage == "recover" {
		code = TaskSubmissionUncertain
	}
	return []ConversionIssue{{Code: code, Severity: SeverityError, Protocol: job.Task.Protocol, Stage: "task_" + stage, Path: "/task", Reason: err.Error(), Suggestion: "Inspect the pinned job and upstream outcome; do not resubmit an uncertain generation."}}
}

// --- job_mapping.go ---

type TaskControl struct {
	Body  Value             `json:"body,omitzero"`
	Query map[string]string `json:"query,omitempty"`
}

func checkTaskFlow(operation Operation, operations map[string]Operation, capabilities CapabilitySet, hasAdapters bool) error {
	flow := operation.Task
	if flow == nil || operation.Transport != HTTPJSON || !capabilities[AsyncJobsCapability] {
		return fmt.Errorf("submit requires an HTTP JSON task flow and tasks.async capability")
	}
	if !hasAdapters {
		return fmt.Errorf("task flows require request and result adapters in both directions")
	}
	for purpose, reference := range map[string]string{"status": flow.Status, "result": flow.Result, "cancel": flow.Cancel} {
		if purpose == "cancel" && reference == "" {
			continue
		}
		linked, exists := operations[reference]
		if !exists || linked.Kind != purpose || linked.Transport != HTTPJSON {
			return fmt.Errorf("task %s reference must name a matching HTTP JSON operation", purpose)
		}
		if !strings.Contains(linked.Path, "{taskId}") {
			return fmt.Errorf("task control endpoint must identify the gateway job with {taskId}")
		}
	}
	if header := flow.IdempotencyHeader; header != "" {
		if isCredentialField(header) || isTransportHeader(header) || !httpguts.ValidHeaderFieldName(header) || strings.EqualFold(header, operation.Auth.Name) {
			return fmt.Errorf("invalid task idempotency header")
		}
		for key := range operation.Headers {
			if strings.EqualFold(key, http.CanonicalHeaderKey(header)) {
				return fmt.Errorf("task idempotency header conflicts with static header")
			}
		}
	}
	return nil
}

func (compiled *Compiled) checkTaskSamples(samples []TaskSample) error {
	seen := map[string]bool{}
	for _, sample := range samples {
		if sample.ID == "" || seen[sample.ID] || compiled.taskMappings[sample.Operation] == nil || !slices.Contains([]string{"decode", "encode", "control"}, sample.Kind) || !slices.Contains([]string{"submit", "status", "result", "cancel"}, sample.Purpose) || sample.Input.IsZero() || sample.Expected.IsZero() {
			return fmt.Errorf("invalid task sample identity, operation, direction or assertion")
		}
		seen[sample.ID] = true
	}
	return nil
}

// ConvertTask uses the compiled mapping evaluator shared with all adapters.
// Purpose is gateway-owned metadata and cannot be supplied by a client body.
// Options carry the same bound execution facts across the durable task phases.
func (compiled *Compiled) ConvertTask(ctx context.Context, operation, kind, purpose string, input Value, options EvaluationContext) (Value, error) {
	mapping, exists := compiled.taskMappings[operation][kind]
	if !exists {
		return Value{}, fmt.Errorf("task mapping is unavailable")
	}
	options.Values = copyObject(options.Values)
	options.Values["operation"] = StringValue(purpose)

	return compiled.executePackageTask(ctx, operation, kind, purpose, mapping, input, options)

}

// DecodeTaskUpdate validates provider state without inventing identities or
// treating missing usage as observed zero. State transitions are checked later.
func (compiled *Compiled) DecodeTaskUpdate(ctx context.Context, operation, purpose string, input Value, options EvaluationContext) (JobUpdate, error) {
	value, err := compiled.ConvertTask(ctx, operation, "decode", purpose, input, options)
	var update JobUpdate
	if err != nil {
		return update, err
	}
	if err := decodeContract(value.Bytes(), &update); err != nil {
		return update, err
	}
	if err := checkTaskUpdate(update, false); err != nil {
		return update, err
	}
	return update, nil
}

func checkTaskUpdate(update JobUpdate, isReceipt bool) error {
	id, err := readString(update.UpstreamID)
	if err != nil || strings.TrimSpace(id) == "" {
		return streamIssue(UpstreamContractViolation, "/task/id", "task identity must be a nonempty string")
	}
	allowed := []TaskStatus{TaskQueued, TaskRunning, TaskCompleted, TaskFailed, TaskCancelled}
	if isReceipt {
		allowed = append(allowed, TaskSubmitting, TaskUncertain)
	}
	if !slices.Contains(allowed, update.Status) {
		return streamIssue(UpstreamContractViolation, "/task/status", "unknown task state")
	}
	check := capabilityCheck{target: Target{Capabilities: CapabilitySet{UsageCapability: true}}, limits: DefaultLimits()}
	check.usage(update.Usage, "/task/usage")
	return IssuesError(check.issues)
}

// EncodeTaskReceipt exposes the gateway identity in the declared client shape.
// Upstream account identities, pinned credentials and internal lease data stay
// outside this mapping input.
func (compiled *Compiled) EncodeTaskReceipt(ctx context.Context, operation, purpose string, receipt JobUpdate, options EvaluationContext) (Value, error) {
	if err := checkTaskUpdate(receipt, true); err != nil {
		return Value{}, err
	}
	value, err := EncodeValue(receipt)
	if err != nil {
		return Value{}, err
	}
	return compiled.ConvertTask(ctx, operation, "encode", purpose, value, options)
}

// EncodeTaskControl encodes a fixed provider operation using its upstream ID.
func (compiled *Compiled) EncodeTaskControl(ctx context.Context, operation, purpose, id string, options EvaluationContext) (TaskControl, error) {
	input, err := EncodeValue(Object{"id": StringValue(id)})
	if err != nil {
		return TaskControl{}, err
	}
	output, err := compiled.ConvertTask(ctx, operation, "control", purpose, input, options)
	var control TaskControl
	if err != nil {
		return control, err
	}
	if err := decodeContract(output.Bytes(), &control); err != nil {
		return control, err
	}
	return control, nil
}

// ApplyTaskControl merges declared dynamic query parameters without overriding
// static routing/authentication. HTTP construction subsequently injects secrets.
func ApplyTaskControl(operation Operation, control TaskControl) (Operation, error) {
	query := map[string]string{}
	for key, value := range operation.Query {
		query[key] = value
	}
	for key, value := range control.Query {
		if _, exists := query[key]; exists || (operation.Auth.Location == "query" && key == operation.Auth.Name) {
			return operation, fmt.Errorf("task query conflicts with a static or credential field")
		}
		query[key] = value
	}
	operation.Query = query
	return operation, nil
}

// --- job_transition.go ---

func CheckJobTransition(previous, next GenerationJob) error {
	identity := func(job GenerationJob) GenerationJob {
		job.Phase, job.Revision = "", 0
		job.UpdatedAt, job.NextAttempt, job.LeaseUntil = time.Time{}, time.Time{}, time.Time{}
		job.IsCancelRequested, job.Usage, job.Issues, job.ProviderError = false, nil, nil, Value{}
		job.Task.Status, job.Task.UpstreamID, job.Task.Result = "", Value{}, nil
		return job
	}
	if !reflect.DeepEqual(identity(previous), identity(next)) {
		return fmt.Errorf("generation job identity is immutable")
	}
	if previous.Phase == JobTerminal || previous.Phase == JobUncertain {
		return fmt.Errorf("terminal or uncertain jobs cannot resume automatically")
	}
	if !previous.Task.UpstreamID.IsZero() && !equalValues(previous.Task.UpstreamID, next.Task.UpstreamID) {
		return fmt.Errorf("generation job upstream identity is immutable")
	}
	if previous.Task.Status == TaskRunning && next.Task.Status == TaskQueued {
		return fmt.Errorf("generation job cannot move from running to queued")
	}
	switch next.Phase {
	case JobSubmitting:
		if previous.Phase != JobSubmitting || next.Task.Status != TaskSubmitting {
			return fmt.Errorf("invalid submitting transition")
		}
	case JobUncertain:
		if previous.Phase != JobSubmitting || next.Task.Status != TaskUncertain {
			return fmt.Errorf("only submission can become uncertain")
		}
	case JobPolling:
		if previous.Phase == JobFetchingResult || (next.Task.Status != TaskQueued && next.Task.Status != TaskRunning) {
			return fmt.Errorf("invalid polling transition")
		}
	case JobFetchingResult:
		if next.Task.Status != TaskCompleted {
			return fmt.Errorf("result retrieval requires completed provider status")
		}
	case JobTerminal:
		if next.Task.Status != TaskCompleted && next.Task.Status != TaskFailed && next.Task.Status != TaskCancelled {
			return fmt.Errorf("terminal job requires terminal provider status")
		}
		if next.Task.Status == TaskCompleted && next.Task.Result == nil {
			return fmt.Errorf("completed job requires a retrieved result")
		}
		if next.Task.Status == TaskCompleted {
			if err := CheckGenerationOutcome(next.Task.Result); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown generation job phase")
	}
	if (next.Phase == JobPolling || next.Phase == JobFetchingResult || next.Phase == JobTerminal) && next.Task.UpstreamID.IsZero() {
		return fmt.Errorf("accepted job requires upstream identity")
	}
	return nil
}

// --- session_adapter.go ---

type SessionAdapter struct {
	ingress, upstream                  *Compiled
	clientOperation, upstreamOperation Operation
	binding                            Binding
	options                            EvaluationContext
	model                              Value
	replay                             *SessionReplay
	mediaSequence                      map[EventOrigin]int64
	terminalWrites                     map[*EventReplay]*atomic.Bool
}

// Release discards translation and replay state after the owner records the
// stopped session's response snapshots.
func (adapter *SessionAdapter) Release() {
	adapter.options.State.Release()
	adapter.replay.Release()
	adapter.mediaSequence = nil
	adapter.terminalWrites = nil
}

func (view RegistryView) NewSessionAdapter(ctx context.Context, ingress, upstream *Compiled, clientOperation, upstreamOperation Operation, binding Binding, options EvaluationContext, model Value) (*SessionAdapter, error) {
	for _, lane := range []struct {
		compiled  *Compiled
		direction Direction
	}{{ingress, DecodeClientEvent}, {upstream, EncodeUpstreamEvent}, {upstream, DecodeEvent}, {ingress, EncodeEvent}} {
		if err := view.CheckDocumentRevision(ctx, lane.compiled, lane.direction); err != nil {
			return nil, err
		}
		if !lane.compiled.Supports(lane.direction) {
			return nil, lane.compiled.runtimeError(lane.direction, lane.compiled.rejectMissingMapping(ctx, lane.direction))
		}
	}
	if err := CheckSessionCompatibility(clientOperation, upstreamOperation); err != nil {
		return nil, err
	}
	if options.operation == nil {
		return nil, operationMetadataError("/operation", "session execution requires bound operation metadata")
	}
	options = options.WithoutWireValidationScope()
	options.inputView, options.valueReader = nil, nil
	options.State = NewEvaluationState()
	limits := ingress.limits
	limits.StateItems = min(limits.StateItems, upstream.limits.StateItems)
	limits.BufferBytes = min(limits.BufferBytes, upstream.limits.BufferBytes)
	replay, err := NewSessionReplay(sessionLaneTarget(ingress, ClientEvent, options), sessionLaneTarget(upstream, UpstreamEvent, options), limits, SessionPolicy{Model: model, CanGenerateAutomatically: upstreamOperation.Session.CanGenerateAutomatically})
	if err != nil {
		return nil, err
	}
	if err := NewObservedStreamBudget(ctx, limits).Bind(options.State, replay); err != nil {
		options.State.Release()
		replay.Release()
		return nil, err
	}
	return &SessionAdapter{ingress: ingress, upstream: upstream, clientOperation: clientOperation, upstreamOperation: upstreamOperation, binding: binding, options: options, model: model, replay: replay, mediaSequence: map[EventOrigin]int64{}}, nil
}

// Convert retains binary bytes only for explicitly matched formats; JSON uses
// the same compiled directions and model checks as offline verification.
func (adapter *SessionAdapter) Convert(ctx context.Context, origin EventOrigin, frame SessionFrame) ([]SessionFrame, error) {
	if adapter.replay.isReleased {
		return nil, streamIssue(InvalidAssociation, "/session", "released session cannot resume")
	}
	if frame.IsBinary {
		return adapter.convertMedia(ctx, origin, frame)
	}
	direction := DecodeEvent
	if origin == ClientEvent {
		direction = DecodeClientEvent
	}
	value, err := ParseObservedValue(ctx, direction, frame.Payload)
	if err != nil {
		return nil, streamIssue(InvalidInput, "/frame", "session text frame must contain one JSON value")
	}
	source, target, decoder, encoder := adapter.upstream, adapter.ingress, DecodeEvent, EncodeEvent
	if origin == ClientEvent {
		source, target, decoder, encoder = adapter.ingress, adapter.upstream, DecodeClientEvent, EncodeUpstreamEvent
	}
	decoded, err := source.decodeFrame(ctx, decoder, value, adapter.options)
	if err != nil {
		return nil, err
	}
	var events []Event
	for _, event := range decoded.Events {
		if err := adapter.checkModel(origin, event); err != nil {
			return nil, err
		}
		accepted, err := adapter.replay.Consume(origin, event)
		if err != nil {
			return nil, err
		}
		if !accepted {
			continue
		}
		if event.Request != nil && !event.Request.Model.IsZero() {
			request := *event.Request
			request.Model = adapter.model
			if origin == ClientEvent {
				request.Model = StringValue(adapter.options.Scope.Model)
			}
			event.Request = &request
		}
		if event.Response != nil && !event.Response.Model.IsZero() {
			response := *event.Response
			response.Model = adapter.model
			event.Response = &response
		}
		events = append(events, event)
	}
	if len(decoded.Events) != 0 && len(events) == 0 {
		return nil, nil
	}
	decoded.Events = events
	var deliveries map[int][]*EventReplay
	if origin == UpstreamEvent {
		decoded.onEmission = func(event Event, index int) {
			switch event.Type {
			case ResponseFinished, OperationFailed, OperationCancelled:
				id, err := readString(event.ResponseID)
				response := adapter.replay.responses[id]
				if err == nil && response != nil && response.terminal == event.Type {
					if deliveries == nil {
						deliveries = make(map[int][]*EventReplay)
					}
					deliveries[index] = append(deliveries[index], response)
				}
			}
		}
	}
	encoded, err := target.encodeFrame(ctx, encoder, decoded, adapter.options)
	if err != nil {
		return nil, err
	}
	frames := make([]SessionFrame, len(encoded))
	for index, value := range encoded {
		frames[index].Payload = value.observedBytes(ctx, encoder, "transport")
		if responses := deliveries[index]; len(responses) != 0 {
			if adapter.terminalWrites == nil {
				adapter.terminalWrites = make(map[*EventReplay]*atomic.Bool)
			}
			receipts := make([]*atomic.Bool, 0, len(responses))
			for _, response := range responses {
				receipt := new(atomic.Bool)
				adapter.terminalWrites[response] = receipt
				receipts = append(receipts, receipt)
			}
			frames[index].delivered = func() {
				for _, receipt := range receipts {
					receipt.Store(true)
				}
			}
		}
	}
	return frames, nil
}

func (adapter *SessionAdapter) checkModel(origin EventOrigin, event Event) error {
	if origin == ClientEvent {
		return IssuesError(CheckClientEvent(event, adapter.upstream, adapter.binding, adapter.options.Scope))
	}
	return IssuesError(CheckModelEvent(event, adapter.upstream, adapter.binding, adapter.options.Scope))
}

func (adapter *SessionAdapter) convertMedia(ctx context.Context, origin EventOrigin, frame SessionFrame) ([]SessionFrame, error) {
	format := adapter.upstreamOperation.Session.OutputMedia
	if origin == ClientEvent {
		format = adapter.clientOperation.Session.InputMedia
	}
	if format == nil {
		return nil, streamIssue(UnsupportedCapability, "/session/media", "binary frame has no declared media format")
	}
	adapter.mediaSequence[origin]++
	media := &Media{Type: format.Type, Format: format.Format, Sequence: Value{raw: strconv.FormatInt(adapter.mediaSequence[origin], 10)}, Reference: Resource{Kind: "transport_frame", ID: StringValue(string(origin) + ":" + strconv.FormatInt(adapter.mediaSequence[origin], 10)), Scope: adapter.options.Scope}}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	event := Event{SchemaVersion: ProtocolCoreVersion, Type: MediaReceived, Media: media}
	if err := adapter.checkModel(origin, event); err != nil {
		return nil, err
	}
	if _, err := adapter.replay.Consume(origin, event); err != nil {
		return nil, err
	}
	return []SessionFrame{frame}, nil
}

// Finish validates the observed session terminal instead of inventing one on EOF.
func (adapter *SessionAdapter) Finish() error {
	return errors.Join(adapter.replay.Finish(),
		adapter.ingress.finishInputEvents(context.Background(), DecodeClientEvent, adapter.options),
		adapter.upstream.finishInputEvents(context.Background(), DecodeEvent, adapter.options))
}

// IsClosed reports an explicit close/failure, never a completed single response.
func (adapter *SessionAdapter) IsClosed() bool { return adapter.replay.isClosed }

// HasFailed distinguishes a forwarded connection-level failure from clean close.
func (adapter *SessionAdapter) HasFailed() bool { return adapter.replay.hasFailed }

// Responses supplies independent terminal/usage snapshots for persistence.
func (adapter *SessionAdapter) Responses() []SessionResponse {
	responses := adapter.replay.Responses()
	for index := range responses {
		if receipt := adapter.terminalWrites[adapter.replay.responses[responses[index].ID]]; receipt != nil {
			responses[index].TerminalDelivered = receipt.Load()
		}
	}
	return responses
}

// ResponseUsage returns snapshots suitable for one settlement per response.
func (adapter *SessionAdapter) ResponseUsage() map[string]*Usage {
	return adapter.replay.ResponseUsage()
}

// EncodeFailure exposes late conversion failures through the declared client
// error event. A protocol without such an encoding still receives an error close.
func (adapter *SessionAdapter) EncodeFailure(ctx context.Context, failure error) (SessionFrame, error) {
	if adapter.replay.isReleased {
		return SessionFrame{}, streamIssue(InvalidAssociation, "/session", "released session cannot resume")
	}
	errorValue, err := EncodeValue(map[string]string{"code": "protocol_session_error", "message": failure.Error()})
	if err != nil {
		return SessionFrame{}, err
	}
	frames, err := adapter.ingress.EncodeFrames(ctx, Event{SchemaVersion: ProtocolCoreVersion, Type: OperationFailed, Error: errorValue}, adapter.options)
	if err != nil {
		return SessionFrame{}, err
	}
	if len(frames) != 1 {
		return SessionFrame{}, streamIssue(InvalidInput, "/frame", "session failure must encode one frame")
	}
	return SessionFrame{Payload: frames[0].observedBytes(ctx, EncodeEvent, "transport")}, nil
}

// --- session_config.go ---

const (
	DefaultSessionFrameBytes  = 1 << 20
	DefaultSessionQueueItems  = 32
	DefaultSessionQueueBytes  = 8 << 20
	DefaultSessionIdleMillis  = 120000
	DefaultSessionPingMillis  = 30000
	DefaultSessionCloseMillis = 5000
)

// MediaFormat is an already encoded binary wire format; no transcoding occurs.
type MediaFormat struct {
	Type   string `json:"type"`
	Format string `json:"format"`
}

// SessionConfig declares bounded duplex transport and permitted server behavior.
// Reconnection/replay is deliberately absent from the supported configuration.
type SessionConfig struct {
	FrameBytes               int          `json:"frameBytes"`
	QueueItems               int          `json:"queueItems"`
	QueueBytes               int          `json:"queueBytes"`
	IdleMillis               int          `json:"idleMillis"`
	PingMillis               int          `json:"pingMillis"`
	CloseMillis              int          `json:"closeMillis"`
	CanGenerateAutomatically bool         `json:"automaticResponses"`
	InputMedia               *MediaFormat `json:"inputMedia,omitempty"`
	OutputMedia              *MediaFormat `json:"outputMedia,omitempty"`
	QueryFields              []string     `json:"queryFields,omitempty"`
	HeaderFields             []string     `json:"headerFields,omitempty"`
}

// DefaultSessionConfig returns visible authoring defaults, not runtime repairs
// for invalid or missing configuration fields.
func DefaultSessionConfig() SessionConfig {
	return SessionConfig{FrameBytes: DefaultSessionFrameBytes, QueueItems: DefaultSessionQueueItems, QueueBytes: DefaultSessionQueueBytes, IdleMillis: DefaultSessionIdleMillis, PingMillis: DefaultSessionPingMillis, CloseMillis: DefaultSessionCloseMillis}
}

func checkSessionTransport(operation Operation, limits Limits) error {
	if operation.Transport != WebSocket {
		if operation.Session != nil || operation.Kind == "session" {
			return fmt.Errorf("session configuration requires WebSocket transport")
		}
		return nil
	}
	if operation.Kind != "session" || operation.Method != http.MethodGet || operation.Session == nil {
		return fmt.Errorf("WebSocket requires session kind, GET and explicit session limits")
	}
	if operation.Framing != nil {
		return fmt.Errorf("WebSocket framing is owned by its transport; declare media in session configuration")
	}
	options := operation.Session
	if err := checkHandshakeFields(options); err != nil {
		return err
	}
	if options.FrameBytes <= 0 || options.FrameBytes > limits.BufferBytes || options.QueueBytes < options.FrameBytes || options.QueueBytes > limits.BufferBytes || options.QueueItems <= 0 || options.QueueItems > limits.StateItems {
		return fmt.Errorf("session frame/queue limits must be positive and within engine limits")
	}
	if options.CloseMillis <= 0 || options.PingMillis <= options.CloseMillis || options.IdleMillis <= options.PingMillis || options.IdleMillis > DefaultSessionIdleMillis {
		return fmt.Errorf("session requires 0 < closeMillis < pingMillis < idleMillis <= %d", DefaultSessionIdleMillis)
	}
	return nil
}

func checkSessionAdapters(operation Operation, capabilities CapabilitySet, canIngress, canUpstream bool) error {
	if !capabilities[SessionsCapability] {
		return fmt.Errorf("WebSocket requires sessions capability")
	}
	options := operation.Session
	for _, media := range []*MediaFormat{options.InputMedia, options.OutputMedia} {
		if media != nil && (media.Type == "" || media.Format == "" || !capabilities[RealtimeMediaCapability]) {
			return fmt.Errorf("binary media requires type, format and media.realtime capability")
		}
	}
	if !canIngress && !canUpstream {
		return fmt.Errorf("WebSocket requires a complete ingress or upstream session adapter")
	}
	return nil
}

// CheckSessionCompatibility rejects binary transcoding and automatic generation
// mismatches before either WebSocket endpoint is opened.
func CheckSessionCompatibility(ingress, upstream Operation) error {
	if ingress.Transport != WebSocket || upstream.Transport != WebSocket || ingress.Session == nil || upstream.Session == nil {
		return streamIssue(UnsupportedCapability, "/transport", "session bridging requires two declared WebSocket operations")
	}
	for _, pair := range [][2]*MediaFormat{{ingress.Session.InputMedia, upstream.Session.InputMedia}, {ingress.Session.OutputMedia, upstream.Session.OutputMedia}} {
		if (pair[0] == nil) != (pair[1] == nil) || (pair[0] != nil && *pair[0] != *pair[1]) {
			return streamIssue(UnsupportedCapability, "/session/media", "binary session media formats differ; transcoding is not supported")
		}
	}
	if upstream.Session.CanGenerateAutomatically && !ingress.Session.CanGenerateAutomatically {
		return streamIssue(UnsupportedCapability, "/session/automaticResponses", "client protocol does not permit automatic upstream responses")
	}
	return nil
}

// --- session_handshake.go ---

type SessionHandshake struct {
	Query   map[string][]string `json:"query"`
	Headers map[string][]string `json:"headers"`
}

func isCredentialField(name string) bool {
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key", "x-goog-api-key", "key", "api_key", "apikey", "api-key", "token", "access_token", "panel_access_token":
		return true
	}
	return false
}

func isTransportHeader(name string) bool {
	name = strings.ToLower(name)
	return strings.HasPrefix(name, "sec-websocket-") || slices.Contains([]string{"host", "connection", "upgrade", "content-length", "transfer-encoding", "te", "trailer", "origin"}, name)
}

func checkHandshakeFields(config *SessionConfig) error {
	for _, entry := range []struct {
		names    []string
		isHeader bool
	}{{config.QueryFields, false}, {config.HeaderFields, true}} {
		seen := map[string]bool{}
		for _, name := range entry.names {
			key := name
			if entry.isHeader {
				key = http.CanonicalHeaderKey(name)
			}
			if name == "" || strings.ContainsAny(name, "\r\n\x00 :") || seen[key] || isCredentialField(name) || (entry.isHeader && isTransportHeader(name)) {
				return fmt.Errorf("handshake fields must be unique noncredential names outside transport headers")
			}
			seen[key] = true
		}
	}
	return nil
}

// BuildSessionHandshake applies declared mapped fields to the same secure HTTP
// request contract as ordinary forwarding. A WebSocket library performs the
// upgrade using this URL/header and the gateway's existing HTTP client.
func BuildSessionHandshake(ctx context.Context, baseURL, credential string, operation Operation, body []byte, parameters map[string]string) (*http.Request, error) {
	var handshake SessionHandshake
	if err := decodeContract(body, &handshake); err != nil {
		return nil, fmt.Errorf("invalid session handshake mapping: %w", err)
	}
	request, err := BuildHTTPRequest(ctx, baseURL, credential, operation, nil, parameters)
	if err != nil {
		return nil, err
	}
	request.Body = nil
	request.Header.Del("Content-Type")
	query := request.URL.Query()
	for name, values := range handshake.Query {
		if !slices.Contains(operation.Session.QueryFields, name) || isCredentialField(name) || (operation.Auth.Location == "query" && name == operation.Auth.Name) {
			return nil, fmt.Errorf("session handshake query field %q is not declared or is reserved", name)
		}
		if _, exists := operation.Query[name]; exists {
			return nil, fmt.Errorf("session handshake query field %q conflicts with operation metadata", name)
		}
		query[name] = slices.Clone(values)
	}
	for name, values := range handshake.Headers {
		if !slices.ContainsFunc(operation.Session.HeaderFields, func(field string) bool { return strings.EqualFold(field, name) }) || isCredentialField(name) || isTransportHeader(name) || (operation.Auth.Location == "header" && strings.EqualFold(name, operation.Auth.Name)) {
			return nil, fmt.Errorf("session handshake header %q is not declared or is reserved", name)
		}
		for key := range operation.Headers {
			if strings.EqualFold(key, name) {
				return nil, fmt.Errorf("session handshake header %q conflicts with operation metadata", name)
			}
		}
		for _, value := range values {
			if strings.ContainsAny(value, "\r\n\x00") {
				return nil, fmt.Errorf("session handshake header contains invalid characters")
			}
		}
		request.Header[http.CanonicalHeaderKey(name)] = slices.Clone(values)
	}
	request.URL.RawQuery = query.Encode()
	return request, nil
}

// --- session_transport.go ---

type SessionFrame struct {
	IsBinary  bool
	Payload   []byte
	delivered func()
}

// SessionConnection separates maintained WebSocket framing from the shared
// bounded session scheduler. Close must immediately unblock Read and Write.
type SessionConnection interface {
	Read(context.Context) (SessionFrame, error)
	Write(context.Context, SessionFrame) error
	Ping(context.Context) error
	Close() error
}

// SessionTranslator runs only in the coordinator goroutine and owns semantic
// association, model authorization, diagnostics and per-response accounting.
type SessionTranslator interface {
	Convert(context.Context, EventOrigin, SessionFrame) ([]SessionFrame, error)
	Finish() error
	IsClosed() bool
}

type sessionPacket struct {
	origin EventOrigin
	frame  SessionFrame
	end    error
}

type sessionQueue struct {
	mu                 sync.Mutex
	packets            []sessionPacket
	changed            chan struct{}
	items, bytes       int
	maxItems, maxBytes int
}

func newSessionQueue(items, bytes int) *sessionQueue {
	return &sessionQueue{changed: make(chan struct{}), maxItems: items, maxBytes: bytes}
}

func (queue *sessionQueue) signal() { close(queue.changed); queue.changed = make(chan struct{}) }

func (queue *sessionQueue) put(ctx context.Context, packet sessionPacket) error {
	size := len(packet.frame.Payload)
	if size > queue.maxBytes {
		return streamIssue(LimitExceeded, "/session/queueBytes", "frame exceeds queue byte budget")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		queue.mu.Lock()
		if queue.items < queue.maxItems && queue.bytes+size <= queue.maxBytes {
			queue.packets = append(queue.packets, packet)
			queue.items++
			queue.bytes += size
			queue.signal()
			queue.mu.Unlock()
			return nil
		}
		changed := queue.changed
		queue.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (queue *sessionQueue) take(ctx context.Context) (sessionPacket, error) {
	for {
		if err := ctx.Err(); err != nil {
			return sessionPacket{}, err
		}
		queue.mu.Lock()
		if len(queue.packets) > 0 {
			packet := queue.packets[0]
			queue.packets[0] = sessionPacket{}
			queue.packets = queue.packets[1:]
			queue.mu.Unlock()
			return packet, nil
		}
		changed := queue.changed
		queue.mu.Unlock()
		select {
		case <-ctx.Done():
			return sessionPacket{}, ctx.Err()
		case <-changed:
		}
	}
}

func (queue *sessionQueue) release(packet sessionPacket) {
	queue.mu.Lock()
	queue.items--
	queue.bytes -= len(packet.frame.Payload)
	queue.signal()
	queue.mu.Unlock()
}

func (queue *sessionQueue) drain(ctx context.Context) error {
	for {
		queue.mu.Lock()
		isEmpty, changed := queue.items == 0, queue.changed
		queue.mu.Unlock()
		if isEmpty {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-changed:
		}
	}
}

// RunSession forwards two independent lanes without reconnecting or replaying
// application messages. Queue budgets include writes in progress; at most one
// additional bounded frame per reader is retained while waiting for capacity.
// A failed write cancels with its own error without counting as drained.
// Cancellation closes both connections and joins every worker.
func RunSession(ctx context.Context, client, upstream SessionConnection, clientConfig, upstreamConfig SessionConfig, translator SessionTranslator) (failure error) {
	ctx, cancel := context.WithCancelCause(ctx)
	var workers sync.WaitGroup
	incoming := newSessionQueue(min(clientConfig.QueueItems, upstreamConfig.QueueItems), min(clientConfig.QueueBytes, upstreamConfig.QueueBytes))
	clientOutput, upstreamOutput := newSessionQueue(clientConfig.QueueItems, clientConfig.QueueBytes), newSessionQueue(upstreamConfig.QueueItems, upstreamConfig.QueueBytes)
	defer func() {
		if err := ctx.Err(); err != nil && errors.Is(failure, err) {
			if cause := context.Cause(ctx); cause != err {
				failure = cause
			}
		}
		if ctx.Err() == nil {
			closeTimeout := time.Duration(min(clientConfig.CloseMillis, upstreamConfig.CloseMillis)) * time.Millisecond
			if failure != nil {
				sendSessionFailure(ctx, clientOutput, translator, failure, clientConfig)
			}
			timer := time.AfterFunc(closeTimeout, func() {
				cancel(context.DeadlineExceeded)
				// A peer may have already ended its reader. Close sockets as well
				// so the remaining close handshake cannot outlive this deadline.
				_ = client.Close()
				_ = upstream.Close()
			})
			var closing sync.WaitGroup
			for _, connection := range []SessionConnection{client, upstream} {
				if graceful, ok := connection.(interface{ FinishSession(error) error }); ok {
					closing.Add(1)
					go func() { defer closing.Done(); _ = graceful.FinishSession(failure) }()
				}
			}
			closing.Wait()
			timer.Stop()
		}
		cancel(context.Canceled)
		_ = client.Close()
		_ = upstream.Close()
		workers.Wait()
	}()
	start := func(work func() error) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := work(); err != nil {
				cancel(err)
			}
		}()
	}
	for _, endpoint := range []struct {
		origin     EventOrigin
		connection SessionConnection
		config     SessionConfig
		output     *sessionQueue
	}{{ClientEvent, client, clientConfig, clientOutput}, {UpstreamEvent, upstream, upstreamConfig, upstreamOutput}} {
		start(func() error {
			return readSessionFrames(ctx, endpoint.connection, endpoint.origin, endpoint.config, incoming)
		})
		direction := EncodeEvent
		if endpoint.origin == UpstreamEvent {
			direction = EncodeUpstreamEvent
		}
		start(func() error {
			return writeSessionFrames(ctx, endpoint.connection, endpoint.config, endpoint.output, direction)
		})
		start(func() error { return pingSession(ctx, endpoint.connection, endpoint.config) })
	}
	for {
		packet, err := incoming.take(ctx)
		if err != nil {
			return context.Cause(ctx)
		}
		if packet.end != nil {
			incoming.release(packet)
			if !errors.Is(packet.end, io.EOF) {
				return packet.end
			}
			return finishSession(ctx, translator, clientOutput, upstreamOutput, min(clientConfig.IdleMillis, upstreamConfig.IdleMillis))
		}
		frames, err := translator.Convert(ctx, packet.origin, packet.frame)
		incoming.release(packet)
		if err != nil {
			return err
		}
		queue, config := clientOutput, clientConfig
		if packet.origin == ClientEvent {
			queue, config = upstreamOutput, upstreamConfig
		}
		for _, frame := range frames {
			if len(frame.Payload) > config.FrameBytes {
				return streamIssue(LimitExceeded, "/session/frameBytes", "encoded frame exceeds peer limit")
			}
			deadline, stop := context.WithTimeout(ctx, time.Duration(config.IdleMillis)*time.Millisecond)
			err := queue.put(deadline, sessionPacket{origin: packet.origin, frame: frame})
			stop()
			if err != nil {
				return fmt.Errorf("session output backpressure: %w", err)
			}
		}
		if translator.IsClosed() {
			return finishSession(ctx, translator, clientOutput, upstreamOutput, min(clientConfig.IdleMillis, upstreamConfig.IdleMillis))
		}
	}
}

func sendSessionFailure(ctx context.Context, queue *sessionQueue, translator SessionTranslator, failure error, config SessionConfig) {
	encoder, ok := translator.(interface {
		EncodeFailure(context.Context, error) (SessionFrame, error)
	})
	if !ok {
		return
	}
	deadline, stop := context.WithTimeout(ctx, time.Duration(config.CloseMillis)*time.Millisecond)
	defer stop()
	frame, err := encoder.EncodeFailure(deadline, failure)
	if err != nil || len(frame.Payload) > config.FrameBytes {
		return
	}
	if err := queue.put(deadline, sessionPacket{frame: frame}); err == nil {
		_ = queue.drain(deadline)
	}
}

func finishSession(ctx context.Context, translator SessionTranslator, clientOutput, upstreamOutput *sessionQueue, idleMillis int) error {
	if err := translator.Finish(); err != nil {
		return err
	}
	deadline, stop := context.WithTimeout(ctx, time.Duration(idleMillis)*time.Millisecond)
	defer stop()
	if err := clientOutput.drain(deadline); err != nil {
		return err
	}
	if err := upstreamOutput.drain(deadline); err != nil {
		return err
	}
	return context.Cause(ctx)
}

func readSessionFrames(ctx context.Context, connection SessionConnection, origin EventOrigin, config SessionConfig, queue *sessionQueue) error {
	for {
		deadline, stop := context.WithTimeout(ctx, time.Duration(config.IdleMillis)*time.Millisecond)
		frame, err := connection.Read(deadline)
		stop()
		if err != nil {
			return queue.put(ctx, sessionPacket{origin: origin, end: err})
		}
		if len(frame.Payload) > config.FrameBytes {
			return queue.put(ctx, sessionPacket{origin: origin, end: streamIssue(LimitExceeded, "/session/frameBytes", "received frame exceeds configured limit")})
		}
		if err := queue.put(ctx, sessionPacket{origin: origin, frame: frame}); err != nil {
			return err
		}
	}
}

func writeSessionFrames(ctx context.Context, connection SessionConnection, config SessionConfig, queue *sessionQueue, direction Direction) error {
	for {
		packet, err := queue.take(ctx)
		if err != nil {
			return err
		}
		deadline, stop := context.WithTimeout(ctx, time.Duration(config.IdleMillis)*time.Millisecond)
		err = connection.Write(deadline, packet.frame)
		stop()
		if err != nil {
			return err
		}
		if packet.frame.delivered != nil {
			packet.frame.delivered()
		}
		queue.release(packet)
	}
}

func pingSession(ctx context.Context, connection SessionConnection, config SessionConfig) error {
	ticker := time.NewTicker(time.Duration(config.PingMillis) * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			deadline, stop := context.WithTimeout(ctx, time.Duration(config.CloseMillis)*time.Millisecond)
			err := connection.Ping(deadline)
			stop()
			if err != nil {
				return err
			}
		}
	}
}
