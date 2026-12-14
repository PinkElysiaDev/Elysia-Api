package protocol

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
)

// --- continuation.go ---

const (
	ContinuationPrefix            = "elysia-continuation.v1."
	reasoningSummaryJoinSeparator = "\n\n"
)

// ContinuationRecord contains only the original signed fragment, not user
// history. Owner and parent are keyed digests; no credential is serialized.
type ContinuationRecord struct {
	Version   int      `json:"version"`
	ID        string   `json:"id"`
	Owner     string   `json:"owner"`
	Session   string   `json:"session,omitempty"`
	Scope     Scope    `json:"scope"`
	Protocol  Identity `json:"protocol"`
	Parent    string   `json:"parent"`
	Ordinal   int      `json:"ordinal"`
	Digest    string   `json:"digest"`
	Node      Node     `json:"node"`
	ExpiresAt int64    `json:"expiresAt"`
}

type ContinuationCodec struct {
	aead cipher.AEAD
	key  []byte
}

func NewContinuationCodec(master []byte) (*ContinuationCodec, error) {
	if len(master) == 0 {
		return nil, fmt.Errorf("continuation encryption requires the configured master key")
	}
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte("elysia/protocol-continuation/v1"))
	key := mac.Sum(nil)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &ContinuationCodec{aead: aead, key: key}, nil
}

func (c *ContinuationCodec) Digest(value string) string {
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *ContinuationCodec) Seal(record ContinuationRecord, limit int) (string, error) {
	raw, err := sonic.ConfigStd.Marshal(record)
	if err != nil {
		return "", err
	}
	if len(raw) > limit {
		return "", fmt.Errorf("continuation record exceeds byte limit")
	}
	nonce := make([]byte, c.aead.NonceSize())
	_, _ = rand.Read(nonce)
	sealed := c.aead.Seal(nonce, nonce, raw, []byte(ContinuationPrefix))
	return ContinuationPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (c *ContinuationCodec) Open(token string, limit int) (ContinuationRecord, error) {
	var record ContinuationRecord
	if !strings.HasPrefix(token, ContinuationPrefix) || len(token) > 2*limit+256 {
		return record, fmt.Errorf("invalid continuation envelope")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, ContinuationPrefix))
	if err != nil || len(raw) < c.aead.NonceSize() {
		return record, fmt.Errorf("invalid continuation encoding")
	}
	clear, err := c.aead.Open(nil, raw[:c.aead.NonceSize()], raw[c.aead.NonceSize():], []byte(ContinuationPrefix))
	if err != nil {
		return record, fmt.Errorf("continuation authentication failed")
	}
	if len(clear) > limit {
		return record, fmt.Errorf("continuation record exceeds byte limit")
	}
	if err = decodeContract(clear, &record); err != nil {
		return record, err
	}
	if record.Version != 1 || record.ExpiresAt <= time.Now().Unix() {
		return record, fmt.Errorf("continuation is expired or has an unsupported version")
	}
	return record, nil
}

func NewContinuationID() (string, error) {
	var raw [24]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:]), nil
}

// hasSignificantReasoningPayload reports whether a reasoning node carries
// non-empty visible payload text. Absent and explicit empty-string payloads
// are semantically equivalent across target wire normalizations.
func hasSignificantReasoningPayload(node Node) bool {
	return !node.Payload.IsZero() && !node.Payload.IsString("")
}

// HasVisibleReasoningPayload reports whether a reasoning node carries any
// visible text or structured reasoning children that must match client history.
func HasVisibleReasoningPayload(node Node) bool {
	return hasSignificantReasoningPayload(node) || len(node.ReasoningContent) > 0 || len(node.Children) > 0
}

// ProjectedSummaryReasoningNode flattens a structured reasoning node whose
// visible text lives solely in plain-text summary children into the equivalent
// plain visible reasoning node emitted by compatible cross-protocol projection.
func ProjectedSummaryReasoningNode(node Node) (Node, bool) {
	if node.Kind != ReasoningNode || len(node.Children) == 0 || hasSignificantReasoningPayload(node) || len(node.ReasoningContent) > 0 {
		return Node{}, false
	}
	var joined strings.Builder
	for i, child := range node.Children {
		if !PlainReasoningTextPart(child) {
			return Node{}, false
		}
		var text string
		if err := child.Payload.Decode(&text); err != nil {
			return Node{}, false
		}
		if i > 0 {
			joined.WriteString(reasoningSummaryJoinSeparator)
		}
		joined.WriteString(text)
	}
	return Node{
		Kind:    ReasoningNode,
		Payload: StringValue(joined.String()),
	}, true
}

// ContinuationRecordMatchesDigest reports whether a sealed continuation record
// matches a client history node's digest directly or via its deterministic
// summary-to-visible projection.
func ContinuationRecordMatchesDigest(record ContinuationRecord, digest string) bool {
	if record.Digest == digest {
		return true
	}
	projected, ok := ProjectedSummaryReasoningNode(record.Node)
	return ok && ContinuationNodeDigest(record.Node) == record.Digest && ContinuationNodeDigest(projected) == digest
}

func normalizeContinuationReasoningPayload(node *Node) {
	if node.Kind == ReasoningNode && !hasSignificantReasoningPayload(*node) {
		node.Payload = Value{}
	}
}

// ContinuationNodeDigest excludes adapter provenance and presentation IDs.
// Actual text, media, arguments and call identity must match exactly.
func ContinuationNodeDigest(node Node) string {
	node = CanonicalReasoning(node)
	normalizeContinuationReasoningPayload(&node)
	node.ID, node.Status, node.Role = Value{}, Value{}, Value{}
	node.Source, node.Native = nil, nil
	node.Resources = nil
	node.Cache = nil
	node.Attributes = nil
	if len(node.Children) > 0 {
		children := cloneNodes(node.Children)
		var clean func([]Node)
		clean = func(nodes []Node) {
			for i := range nodes {
				n := &nodes[i]
				normalizeContinuationReasoningPayload(n)
				n.ID, n.Status, n.Role = Value{}, Value{}, Value{}
				n.Source, n.Native, n.Resources, n.Cache, n.Attributes = nil, nil, nil, nil, nil
				clean(n.Children)
			}
		}
		clean(children)
		node.Children = children
	}
	if node.ReasoningContent != nil {
		parts := comparableNodes(node.ReasoningContent)
		if parts == nil {
			parts = []Node{}
		}
		node.ReasoningContent = parts
	}
	if hasLargeContinuationPayload(&node) {
		return hashContinuationNode(node)
	}
	// Small nodes need no constructed projection or intermediate immutable Value.
	raw, err := sonic.ConfigStd.Marshal(node)
	if err != nil {
		raw = nil
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// IsContinuationResource enumerates opaque provider state that can be sealed
// and restored. Other resources, including file/session references, stay scoped.
func IsContinuationResource(resource Resource) bool {
	return resource.Kind == "signature" || resource.Kind == "encrypted_content"
}

func HasContinuationState(node Node) bool {
	for _, resource := range node.Resources {
		if IsContinuationResource(resource) {
			return true
		}
	}
	return false
}

func HasSignature(node Node) bool {
	for _, r := range node.Resources {
		if r.Kind == "signature" {
			return true
		}
	}
	return false
}

func validateContinuationTarget(record ContinuationRecord, owner string, scope Scope, target Identity) error {
	if record.Owner != owner || !CheckScope(record.Scope, scope) || record.Protocol.Family != target.Family || record.Protocol.WireVersion != target.WireVersion {
		return fmt.Errorf("continuation owner, account, model or protocol differs")
	}
	return nil
}

func appendContinuationResources(dst []Resource, src []Resource) []Resource {
	for _, r := range src {
		if IsContinuationResource(r) {
			dst = append(dst, r)
		}
	}
	return dst
}

// RestoreContinuation attaches only authenticated state to an unchanged owner.
// Never replace visible client content with a stored "similar" reply.
func RestoreContinuation(node *Node, record ContinuationRecord, owner string, scope Scope, target Identity) error {
	if err := validateContinuationTarget(record, owner, scope, target); err != nil {
		return err
	}
	digest := ContinuationNodeDigest(*node)
	isSummaryProjection := false
	if digest != record.Digest {
		projected, ok := ProjectedSummaryReasoningNode(record.Node)
		if !ok || ContinuationNodeDigest(record.Node) != record.Digest || digest != ContinuationNodeDigest(projected) {
			return fmt.Errorf("continuation content changed")
		}
		isSummaryProjection = true
	}
	if isSummaryProjection {
		node.ReasoningForm = record.Node.ReasoningForm
		node.Children = cloneNodes(record.Node.Children)
		node.ReasoningContent = cloneNodes(record.Node.ReasoningContent)
		node.Payload = Value{}
	}
	if HasContinuationState(*node) {
		return nil
	}
	node.Resources = appendContinuationResources(node.Resources, record.Node.Resources)
	node.Source = record.Node.Source
	node.Native = record.Node.Native
	return nil
}

// RestoreEmptyReasoningContinuation reconstructs an authenticated opaque
// reasoning node (carrying no visible text or children) when the client wire
// protocol cannot represent an empty reasoning block on the wire.
func RestoreEmptyReasoningContinuation(record ContinuationRecord, owner string, scope Scope, target Identity) (Node, error) {
	if err := validateContinuationTarget(record, owner, scope, target); err != nil {
		return Node{}, err
	}
	if record.Node.Kind != ReasoningNode || HasVisibleReasoningPayload(record.Node) {
		return Node{}, fmt.Errorf("continuation requires an unchanged visible history node")
	}
	if ContinuationNodeDigest(record.Node) != record.Digest {
		return Node{}, fmt.Errorf("continuation content changed")
	}
	resources := appendContinuationResources(nil, record.Node.Resources)
	if len(resources) == 0 {
		return Node{}, fmt.Errorf("continuation carries no protected state")
	}
	return Node{
		Kind:          ReasoningNode,
		ReasoningForm: record.Node.ReasoningForm,
		Resources:     resources,
		Source:        record.Node.Source,
		Native:        record.Node.Native,
	}, nil
}

// --- continuation_binding.go ---

type SealedContinuation struct {
	token, id string
	identity  continuationIdentity
	source    Identity
	scope     Scope
	keys      []string
	bytes     int
	persisted bool
}

type continuationIdentity struct {
	ordinal int
	digest  string
}

// SealState seals the existing record format and retains only bounded proof metadata.
func (codec *ContinuationCodec) SealState(record ContinuationRecord, limit int) (*SealedContinuation, error) {
	token, err := codec.Seal(record, limit)
	if err != nil {
		return nil, err
	}
	state := &SealedContinuation{token: token, id: record.ID, identity: continuationIdentity{record.Ordinal, record.Digest}, source: record.Protocol, scope: record.Scope, bytes: len(token) + len(record.ID) + len(record.Digest)}
	keys := make(map[string]bool, len(record.Node.Resources))
	for _, resource := range record.Node.Resources {
		if IsContinuationResource(resource) {
			key := record.Digest + ":" + ContinuationResourceKey(resource)
			if !keys[key] {
				keys[key] = true
				state.keys = append(state.keys, key)
				state.bytes += len(key)
			}
		}
	}
	return state, nil
}

// Token returns the authenticated envelope for the existing persistence interface.
func (state *SealedContinuation) Token() string { return state.token }

// MarkPersisted records the host's successful persistence write for this sealed entry.
func (state *SealedContinuation) MarkPersisted() { state.persisted = true }

// ContinuationBinding owns one response's carrier delivery and recovery facts.
// It shares immutable tokens; it does not retain the source response or history.
type ContinuationBinding struct {
	retention                             streamReservation
	compiled                              *Compiled
	direction                             Direction
	source                                Identity
	scope                                 Scope
	plan                                  *compiledContinuationOutput
	entries                               []*SealedContinuation
	captured                              map[continuationIdentity]bool
	resources                             map[string]*SealedContinuation
	bytes, committed, batchEnd, confirmed int
	isRendering                           bool
	deliveryAborted                       bool
	emitted                               map[string]bool
	tokenView                             plannedOutput
}

// BindContinuation pins one target plan before resources are captured. A target
// without a carrier can still retain persistence evidence, never client delivery.
func (compiled *Compiled) BindContinuation(direction Direction, source Identity, scope Scope, allowClient bool) (*ContinuationBinding, error) {
	if direction != EncodeResponse && direction != EncodeEvent {
		return nil, operationMetadataError("/continuation", "continuation binding requires a package output direction")
	}
	plan := compiled.continuationOutput(direction)
	if !allowClient {
		plan = nil
	}
	return &ContinuationBinding{compiled: compiled, direction: direction, source: source, scope: scope, plan: plan}, nil
}

// Append adds a sealed entry only to its original source protocol and scope.
func (binding *ContinuationBinding) Append(state *SealedContinuation) error {
	if binding.deliveryAborted {
		return operationMetadataError("/continuation", "aborted carrier output cannot accept another entry")
	}
	if state == nil || state.token == "" || state.source != binding.source || state.scope != binding.scope {
		return operationMetadataError("/continuation", "sealed state belongs to a different source or scope")
	}
	if binding.isRendering {
		return operationMetadataError("/continuation", "cannot append while a carrier batch awaits delivery")
	}
	limits := binding.compiled.limits
	if len(binding.entries) >= limits.StateItems {
		return resourceFailure("continuation", "items", limits.StateItems, len(binding.entries)+1)
	}
	if binding.bytes+state.bytes > limits.BufferBytes {
		return resourceFailure("continuation", "bytes", limits.BufferBytes, binding.bytes+state.bytes)
	}
	if err := binding.retention.check(len(binding.entries)+1, binding.bytes+state.bytes); err != nil {
		return err
	}
	if binding.resources == nil {
		binding.resources = map[string]*SealedContinuation{}
		binding.captured = map[continuationIdentity]bool{}
	}
	for _, key := range state.keys {
		binding.resources[key] = state
	}
	binding.entries = append(binding.entries, state)
	binding.captured[state.identity] = true
	binding.bytes += state.bytes
	binding.retention.commit(len(binding.entries), binding.bytes)
	return nil
}

// HasCaptured reports an authenticated entry already retained for this output
// position. The index shares the sealed record's identity and budget.
func (binding *ContinuationBinding) HasCaptured(ordinal int, digest string) bool {
	return binding.captured[continuationIdentity{ordinal, digest}]
}

// WithContinuation binds host-created recovery facts and the caller's fixed requirement.
func (route ConversionContext) WithContinuation(binding *ContinuationBinding, requireClient bool) ConversionContext {
	route.continuation, route.requireContinuation = binding, requireClient
	return route
}

// WithContinuation supplies only sealed carrier values to the selected output mapping.
func (options EvaluationContext) WithContinuation(binding *ContinuationBinding) EvaluationContext {
	options.continuation = binding
	return options
}

// HasPending reports client-planned tokens not yet confirmed as delivered.
func (binding *ContinuationBinding) HasPending() bool {
	return binding != nil && binding.plan != nil && binding.committed < len(binding.entries)
}

// Finish rejects a successful termination that never delivered its planned carriers.
func (binding *ContinuationBinding) Finish() error {
	if binding != nil && binding.deliveryAborted {
		return operationMetadataError("/continuation", "aborted carrier output cannot finish successfully")
	}
	if binding.HasPending() {
		return operationMetadataError("/continuation", "stream ended before its continuation carriers were delivered")
	}
	return nil
}

// CommitDelivery consumes one confirmed batch only after the host's writes and flush succeed.
func (binding *ContinuationBinding) CommitDelivery() error {
	if binding == nil {
		return nil
	}
	if binding.deliveryAborted {
		return operationMetadataError("/continuation", "aborted carrier output cannot commit delivery")
	}
	if budget := binding.retention.budget; budget != nil {
		if err := budget.Check(); err != nil {
			return err
		}
	}
	if err := binding.CheckPendingDelivery(); err != nil || !binding.isRendering {
		return err
	}
	binding.committed = binding.batchEnd
	binding.confirmed = 0
	binding.isRendering = false
	binding.emitted = nil
	binding.tokenView = plannedOutput{}
	binding.retention.commit(len(binding.entries), binding.bytes)
	return nil
}

func (binding *ContinuationBinding) CheckPendingDelivery() error {
	if binding != nil && binding.isRendering && binding.confirmed != binding.batchEnd-binding.committed {
		return operationMetadataError("/continuation", "carrier output did not confirm every planned token")
	}
	return nil
}

// AbortDelivery revokes only the pending client delivery, preserving prior
// delivery and persistence facts. The failed response cannot render again.
func (binding *ContinuationBinding) AbortDelivery() {
	binding.deliveryAborted = true
	binding.isRendering = false
	binding.confirmed = 0
	binding.emitted = nil
	binding.tokenView = plannedOutput{}
	binding.retention.commit(len(binding.entries), binding.bytes)
}

// Release drops owned tokens and indexes after the response settles. Sealed
// persistence receipts and the committed delivery count remain unchanged.
func (binding *ContinuationBinding) Release() {
	binding.AbortDelivery()
	binding.entries, binding.resources, binding.captured = nil, nil, nil
	binding.bytes = 0
	binding.retention.release()
}

func (binding *ContinuationBinding) check(compiled *Compiled, direction Direction, scope Scope) error {
	if binding.deliveryAborted {
		return operationMetadataError("/continuation", "aborted carrier output cannot resume")
	}
	if binding.compiled != compiled || binding.direction != direction || binding.scope != scope {
		return operationMetadataError("/continuation", "carrier plan belongs to another revision, direction or scope")
	}
	return nil
}

func (binding *ContinuationBinding) startBatch() error {
	batchEnd := len(binding.entries)
	items := make([]JSONOutput, 0, batchEnd-binding.committed)
	for _, state := range binding.entries[binding.committed:batchEnd] {
		items = append(items, JSONObject(map[string]JSONOutput{"id": JSONLeaf(StringValue(state.id)), "token": JSONLeaf(StringValue(state.token))}))
	}
	output := JSONOutput{node: &jsonOutputNode{items: items}}
	view := plannedOutput{output, normalizedOutputBytes(output)}
	if retained := binding.bytes + view.bytes; retained > binding.compiled.limits.BufferBytes {
		return resourceFailure("continuation", "bytes", binding.compiled.limits.BufferBytes, retained)
	}
	if err := binding.retention.check(len(binding.entries), binding.bytes+view.bytes); err != nil {
		return err
	}
	binding.batchEnd, binding.confirmed = batchEnd, 0
	binding.emitted = make(map[string]bool, batchEnd-binding.committed)
	for _, state := range binding.entries[binding.committed:batchEnd] {
		binding.emitted[state.token] = false
	}
	binding.tokenView = view
	binding.isRendering = true
	binding.retention.commit(len(binding.entries), binding.bytes+view.bytes)
	return nil
}

func (binding *ContinuationBinding) tokenOutput() plannedOutput { return binding.tokenView }

func (compiled *Compiled) encodeContinuation(ctx context.Context, wire Value, options EvaluationContext, direction Direction) (plannedOutput, bool, error) {
	binding := options.continuation
	if binding == nil {
		return plannedOutput{}, false, nil
	}
	if err := binding.check(compiled, direction, options.Scope); err != nil {
		return plannedOutput{}, false, err
	}
	if !binding.HasPending() {
		return plannedOutput{}, false, nil
	}
	if binding.isRendering {
		return plannedOutput{}, false, operationMetadataError("/continuation", "previous carrier batch has not completed delivery")
	}
	view := newInputView(wire)
	state := evaluation{ctx: ctx, input: wire, root: wire, inputView: view, valueReader: &view.borrowed, objectReader: view.objectReader(), runtime: bindEvaluationRuntime(compiled, direction, options), budget: &evaluationBudget{limits: compiled.limits, stepLimit: compiled.limits.Nodes}}
	state.observeDocument(ctx, direction)
	if binding.plan.when.isBound() {
		value, err := binding.plan.when.evaluate(state)
		if err != nil {
			return plannedOutput{}, false, compiled.mappingError(direction, err)
		}
		matches, err := readBoolean(value)
		if err != nil {
			return plannedOutput{}, false, err
		}
		if !matches {
			return plannedOutput{}, false, nil
		}
	}
	if err := binding.startBatch(); err != nil {
		return plannedOutput{}, false, compiled.mappingError(direction, err)
	}
	output, err := binding.plan.program.build(state)
	if err == nil {
		err = checkPlannedOutputLimits(output, compiled.limits, "continuation_output")
	}
	if err != nil {
		return plannedOutput{}, false, compiled.mappingError(direction, err)
	}
	return output, true, nil
}

// EncodeContinuationResponse inserts sealed values without repeating final wire validation.
func (compiled *Compiled) EncodeContinuationResponse(ctx context.Context, wire Value, options EvaluationContext) (Value, error) {
	output, changed, err := compiled.encodeContinuation(ctx, wire, options, EncodeResponse)
	if err != nil || !changed {
		return wire, err
	}
	return output.output.Encode(ctx)
}

// EncodeContinuationFrame returns nil when this frame is not a carrier boundary.
// The caller retains the original frame and its established delivery schedule.
func (compiled *Compiled) EncodeContinuationFrame(ctx context.Context, wire Value, options EvaluationContext) ([]Value, error) {
	output, changed, err := compiled.encodeContinuation(ctx, wire, options, EncodeEvent)
	if err != nil || !changed {
		return nil, err
	}
	return encodeContinuationFrames(ctx, output)
}

// EncodeContinuationTransformedFrames pairs an expanded carrier batch with the
// same read-only carrier program applied before final wire rules. Pairing does
// not assume that the original frame is last. The common unchanged path shares
// the resulting frames and evaluates the carrier program only once.
func (compiled *Compiled) EncodeContinuationTransformedFrames(ctx context.Context, before, after Value, options EvaluationContext) ([]Value, []Value, error) {
	output, changed, err := compiled.encodeContinuation(ctx, after, options, EncodeEvent)
	if err != nil || !changed {
		return nil, nil, err
	}
	frames, err := encodeContinuationFrames(ctx, output)
	if err != nil {
		return nil, nil, err
	}
	if before.raw == after.raw {
		return frames, frames, nil
	}
	binding := options.continuation
	view := newInputView(before)
	state := evaluation{ctx: ctx, input: before, root: before, inputView: view, valueReader: &view.borrowed, objectReader: view.objectReader(), runtime: bindEvaluationRuntime(compiled, EncodeEvent, options), budget: &evaluationBudget{limits: compiled.limits, stepLimit: compiled.limits.Nodes}}
	state.observeDocument(ctx, EncodeEvent)
	if binding.plan.when.isBound() {
		selected, err := binding.plan.when.evaluate(state)
		if err != nil {
			return nil, nil, err
		}
		matches, err := readBoolean(selected)
		if err != nil {
			return nil, nil, err
		}
		if !matches {
			return nil, nil, operationMetadataError("/continuation", "wire edit changed the carrier boundary")
		}
	}
	original, err := binding.plan.program.build(state)
	if err != nil {
		return nil, nil, err
	}
	if err := checkPlannedOutputLimits(original, compiled.limits, "continuation_output"); err != nil {
		return nil, nil, err
	}
	beforeFrames, err := encodeContinuationFrames(ctx, original)
	if err != nil {
		return nil, nil, err
	}
	if len(beforeFrames) != len(frames) {
		return nil, nil, operationMetadataError("/continuation", "wire edit changed carrier batch cardinality")
	}
	return beforeFrames, frames, nil
}

func encodeContinuationFrames(ctx context.Context, output plannedOutput) ([]Value, error) {
	items, err := plannedArrayItems(output.output)
	if err != nil {
		return nil, err
	}
	frames := make([]Value, len(items))
	for i, item := range items {
		frames[i], err = item.Encode(ctx)
		if err != nil {
			return nil, err
		}
	}
	return frames, nil
}

func (binding *ContinuationBinding) observe(ctx context.Context, view *inputView) error {
	if binding == nil || !binding.isRendering {
		return nil
	}
	state := evaluation{ctx: ctx, input: view.value, root: view.value, inputView: view, valueReader: &view.borrowed, objectReader: view.objectReader(), budget: &evaluationBudget{limits: binding.compiled.limits, stepLimit: binding.compiled.limits.Nodes}}
	state.observeDocument(ctx, binding.direction)
	output, err := binding.plan.emitted.build(state)
	if err != nil {
		return binding.compiled.mappingError(binding.direction, err)
	}
	items, err := plannedArrayItems(output.output)
	if err != nil {
		return err
	}
	for _, item := range items {
		token, err := readPlannedString(item)
		if err != nil {
			return err
		}
		seen, exists := binding.emitted[token]
		if !exists || seen {
			return operationMetadataError("/continuation", "output confirmed an unknown or repeated carrier")
		}
		binding.emitted[token] = true
		binding.confirmed++
	}
	return nil
}

// ValidateContinuationResponse shares final shape validation and carrier observation.
func (compiled *Compiled) ValidateContinuationResponse(ctx context.Context, wire Value, options EvaluationContext) error {
	options = options.withInputView(wire)
	view := options.inputView
	if err := view.checkResources(ctx, wire, compiled.limits, "continuation_output"); err != nil {
		return resourceIssue(err, compiled.identity, EncodeResponse, "encode.response")
	}
	if err := compiled.validateWireInputView(ctx, EncodeResponse, view, compiled.limits, compiled.selectFinalWireContract(EncodeResponse)); err != nil {
		return err
	}
	return compiled.validateContinuationResponseView(ctx, view, options)
}

func (compiled *Compiled) validateContinuationResponseView(ctx context.Context, view *inputView, options EvaluationContext) error {
	binding := options.continuation
	if binding == nil {
		return nil
	}
	if err := binding.check(compiled, EncodeResponse, options.Scope); err != nil {
		return err
	}
	if err := binding.observe(ctx, view); err != nil {
		return err
	}
	if binding.HasPending() && (!binding.isRendering || binding.confirmed != binding.batchEnd-binding.committed) {
		return operationMetadataError("/continuation", "response omitted planned continuation carriers")
	}
	return nil
}

// ConsumeContinuation validates one actual output frame and observes carrier
// values in the same view; delivery advances only through CommitDelivery.
func (validation *WireStreamValidation) ConsumeContinuation(ctx context.Context, frame Value, options EvaluationContext) error {
	if validation.packageStream == nil {
		return fmt.Errorf("continuation output requires a package stream")
	}
	return validation.ConsumeTransformed(ctx, frame, frame, options)
}

// --- continuation_conversion.go ---

type ProtocolRecoveryDisposition struct {
	Kinds         []string    `json:"kinds"`
	PreserveWhen  *Expression `json:"preserveWhen,omitempty"`
	OnUnavailable string      `json:"onUnavailable"`
}

type continuationRecoveryOptions struct {
	Target      Identity                    `json:"target"`
	MappingHash string                      `json:"mappingHash"`
	Policy      ProtocolRecoveryDisposition `json:"policy"`
	Expressions map[string]Expression       `json:"expressions,omitempty"`
	preserve    runtimeExpression
}

func (compiled *Compiled) compileRecoveryDefault(declaration ProtocolConversionDefault, compiler *expressionCompiler) (ConversionRule, error) {
	if declaration.Steps != nil || declaration.Control != nil || declaration.Auxiliary != nil || declaration.Collection || declaration.FrameUsage {
		return ConversionRule{}, fmt.Errorf("recovery must be an independent target rule")
	}
	direction := controlDirection(declaration.Phase, false)
	if declaration.Phase != ConversionRequest && declaration.Phase != ConversionResponse && declaration.Phase != ConversionEvent || !compiled.Supports(direction) {
		return ConversionRule{}, fmt.Errorf("recovery requires an implemented request or response direction")
	}
	options := continuationRecoveryOptions{Target: compiled.identity, MappingHash: compiled.mappings[direction].definitionHash, Policy: *declaration.Recovery}
	references := map[string]Expression{}
	previous := compiler.mappingReferences
	compiler.mappingReferences = references
	plan, err := compileRecoveryPredicate(options.Policy, compiler, "/mapping/conversionDefaults/"+declaration.ID+"/recovery")
	compiler.mappingReferences = previous
	if err != nil {
		return ConversionRule{}, err
	}
	options.preserve, options.Expressions = plan, references
	raw, err := EncodeValue(options)
	if err != nil {
		return ConversionRule{}, err
	}
	rule := ConversionRule{ID: declaration.ID, Order: declaration.Order, Enabled: declaration.Enabled, Phase: declaration.Phase, Match: declaration.Match, Action: "continuation_recovery", Value: raw}
	fingerprint, err := conversionRuleFingerprint(rule)
	if err != nil {
		return ConversionRule{}, err
	}
	options.Policy.PreserveWhen, options.Expressions = nil, nil
	rule.preparedOption = &preparedConversionOption{phase: rule.Phase, limits: compiler.limits, declarationHash: fingerprint, option: conversionOption{raw: raw, value: options}}
	return rule, nil
}

func compileRecoveryPredicate(policy ProtocolRecoveryDisposition, compiler *expressionCompiler, path string) (runtimeExpression, error) {
	if len(policy.Kinds) == 0 || len(policy.Kinds) > 2 || policy.OnUnavailable != "degrade" && policy.OnUnavailable != "reject" {
		return runtimeExpression{}, fmt.Errorf("%s: recovery requires protected kinds and explicit unavailable behavior", path)
	}
	for i, kind := range policy.Kinds {
		if kind != "signature" && kind != "encrypted_content" || slices.Contains(policy.Kinds[:i], kind) {
			return runtimeExpression{}, fmt.Errorf("%s/kinds: only distinct signature and encrypted_content are recoverable", path)
		}
	}
	return compileWireRuntimePredicate(policy.PreserveWhen, path+"/preserveWhen", expressionScope{coreInput: reflect.TypeFor[Node]()}, compiler, 1)
}

func compileContinuationRecovery(rule ConversionRule, limits Limits) (conversionOption, error) {
	if rule.Path != "" || rule.Expression != nil || rule.Match.Path != "" || rule.Match.Present != nil || rule.Match.NodeKind != "" {
		return conversionOption{}, fmt.Errorf("recovery rules accept route matches only")
	}
	if prepared := rule.preparedOption; prepared != nil && prepared.phase == rule.Phase && prepared.limits == limits && prepared.option.raw == rule.Value {
		fingerprint, err := conversionRuleFingerprint(rule)
		if err != nil {
			return conversionOption{}, err
		}
		if fingerprint == prepared.declarationHash {
			return prepared.option, nil
		}
	}
	var options continuationRecoveryOptions
	if err := decodeContract(rule.Value.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	if options.Target.DefinitionID == "" || options.MappingHash == "" {
		return conversionOption{}, fmt.Errorf("recovery requires a pinned target mapping")
	}
	compiler := newExpressionCompiler(limits, options.Expressions)
	var err error
	options.preserve, err = compileRecoveryPredicate(options.Policy, compiler, "/rules/"+rule.ID+"/recovery")
	if err != nil {
		return conversionOption{}, err
	}
	compiler.releaseGraph()
	options.Policy.PreserveWhen, options.Expressions = nil, nil
	return conversionOption{raw: rule.Value, value: options}, nil
}

// HasContinuationRecovery reports effective enabled recovery declarations without
// scanning authored business identifiers or probing resource contents.
func (conversion *CompiledConversion) HasContinuationRecovery(phase ConversionPhase, route ConversionContext) bool {
	if conversion == nil {
		return false
	}
	for _, rule := range conversion.recovery[phase] {
		if rule.Match.matchesRoute(route) {
			return true
		}
	}
	return false
}

func (options continuationRecoveryOptions) preserves(ctx context.Context, node *Node, route ConversionContext, limits Limits) (bool, error) {
	if options.Target != route.Target {
		return false, operationMetadataError("/continuation", "recovery target differs from the pinned mapping")
	}
	if !options.preserve.isBound() {
		return false, nil
	}
	contextValue, err := EncodeValue(route)
	if err != nil {
		return false, err
	}
	read := func(pointer []string) (JSONOutput, error) { return readCoreNode(*node, pointer, nil) }
	state := evaluation{ctx: ctx, inputReader: read, rootReader: read, context: contextValue, valueReader: &valueReader{}, budget: &evaluationBudget{limits: limits, stepLimit: limits.Nodes}}
	value, err := options.preserve.evaluate(state)
	if err != nil {
		return false, err
	}
	preserve, err := readBoolean(value)
	if err != nil || !preserve {
		return false, err
	}
	source := route.Source
	if node.Source != nil {
		source = node.Source.Protocol
	}
	return source.Family == route.Target.Family && source.WireVersion == route.Target.WireVersion, nil
}

// NeedsContinuationRecovery selects actual protected resources before sealing.
func (conversion *CompiledConversion) NeedsContinuationRecovery(ctx context.Context, phase ConversionPhase, node Node, route ConversionContext) (bool, error) {
	if conversion == nil {
		return false, nil
	}
	for _, rule := range conversion.recovery[phase] {
		if !rule.Match.matchesRoute(route) {
			continue
		}
		options := conversion.options[rule.ID].value.(continuationRecoveryOptions)
		if !options.hasResources(&node) {
			continue
		}
		preserve, err := options.preserves(ctx, &node, route, conversion.limits)
		if err != nil {
			return false, err
		}
		if preserve {
			continue
		}
		return true, nil
	}
	return false, nil
}

func (options continuationRecoveryOptions) hasResources(node *Node) bool {
	for _, resource := range node.Resources {
		if slices.Contains(options.Policy.Kinds, resource.Kind) {
			return true
		}
	}
	return false
}

func nodesHaveResources(nodes []Node) bool {
	for i := range nodes {
		n := &nodes[i]
		if len(n.Resources) != 0 || nodesHaveResources(n.Children) || nodesHaveResources(n.ReasoningContent) {
			return true
		}
	}
	return false
}

func (conversion *CompiledConversion) applyContinuationRecovery(ctx context.Context, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink) (bool, error) {
	options := conversion.options[rule.ID].value.(continuationRecoveryOptions)
	if binding := route.continuation; binding != nil {
		if binding.source != route.Source || binding.compiled.identity != route.Target || binding.scope != route.Scope || binding.compiled.mappings[binding.direction].definitionHash != options.MappingHash {
			return false, operationMetadataError("/continuation", "recovery evidence differs from the current source, target, scope or mapping")
		}
	}
	// Fast zero-alloc check: if no node carries resources, recovery is a no-op.
	switch value := document.(type) {
	case *Request:
		if !nodesHaveResources(value.Content) {
			return false, nil
		}
	case *Response:
		if !nodesHaveResources(value.Content) {
			return false, nil
		}
	case *Event:
		hasItem := value.Item != nil && (len(value.Item.Resources) != 0 || nodesHaveResources(value.Item.Children) || nodesHaveResources(value.Item.ReasoningContent))
		hasResp := value.Response != nil && nodesHaveResources(value.Response.Content)
		if !hasItem && !hasResp {
			return false, nil
		}
	default:
		return false, nil
	}
	changed := false
	var visitNode func(*Node, string) error
	var visit func([]Node, string) error
	visit = func(nodes []Node, path string) error {
		for i := range nodes {
			if err := visitNode(&nodes[i], fmt.Sprintf("%s/%d", path, i)); err != nil {
				return err
			}
		}
		return nil
	}
	visitNode = func(node *Node, at string) error {
		preserve := true
		if options.hasResources(node) {
			var err error
			preserve, err = options.preserves(ctx, node, route, conversion.limits)
			if err != nil {
				return err
			}
		}
		if !preserve {
			kept := make([]Resource, 0, len(node.Resources))
			digest := ""
			for j, resource := range node.Resources {
				if !slices.Contains(options.Policy.Kinds, resource.Kind) {
					kept = append(kept, resource)
					continue
				}
				if digest == "" {
					if observation := route.continuationEvent; observation != nil && at == "/item/0" {
						entity := observation.entity
						if entity.binding != route.continuation || entity.isChanged || !observation.unchanged(document) {
							return operationMetadataError("/continuation", "conversion changed content bound to authenticated continuation")
						}
						entity.isRecovering = true
						digest = entity.digest
					} else {
						digest = ContinuationNodeDigest(*node)
					}
				}
				var sealed *SealedContinuation
				binding := route.continuation
				if binding != nil {
					sealed = binding.resources[digest+":"+ContinuationResourceKey(resource)]
				}
				hasClient := sealed != nil && binding.plan != nil
				hasRecovery := sealed != nil && (sealed.persisted || hasClient)
				if route.requireContinuation && rule.Phase != ConversionRequest && !hasClient {
					return conversion.recoveryIssue(rule, route, "/continuation", sink, false, true, "required continuation state has no client delivery plan")
				}
				if err := conversion.recoveryIssue(rule, route, fmt.Sprintf("%s/resources/%d", at, j), sink, hasRecovery, options.Policy.OnUnavailable == "reject" && !hasRecovery, "protected provider state requires the declared recovery channel"); err != nil {
					return err
				}
			}
			node.Resources = kept
			changed = true
		}
		if err := visit(node.Children, at+"/children"); err != nil {
			return err
		}
		if err := visit(node.ReasoningContent, at+"/reasoningContent"); err != nil {
			return err
		}
		return nil
	}
	switch value := document.(type) {
	case *Request:
		if err := visit(value.Content, "/content"); err != nil {
			return false, err
		}
	case *Response:
		if err := visit(value.Content, "/content"); err != nil {
			return false, err
		}
	case *Event:
		if value.Item != nil {
			items := []Node{*value.Item}
			if err := visit(items, "/item"); err != nil {
				return false, err
			}
			*value.Item = items[0]
		}
		if value.Response != nil {
			if err := visit(value.Response.Content, "/response/content"); err != nil {
				return false, err
			}
		}
	}
	return changed, nil
}

func (conversion *CompiledConversion) recoveryIssue(rule ConversionRule, route ConversionContext, path string, sink *DiagnosticSink, recoverable, reject bool, reason string) error {
	issue := ConversionIssue{Code: ConversionDegraded, Severity: SeverityWarning, Fidelity: "lossy_compatible", Protocol: route.Target, Direction: controlDirection(rule.Phase, false), Stage: "conversion." + string(rule.Phase), Path: path, Reason: reason, RuleID: rule.ID, PolicyHash: conversion.Hash, PolicyRevision: conversion.RuleRevisions[rule.ID], Evidence: conversion.Origins[rule.ID]}
	if recoverable {
		issue.Fidelity = "recoverable_wrapped"
		issue.Reason = "protected provider state retained in authenticated continuation"
	}
	if reject || !recoverable && conversion.Policy.Mode == "strict" {
		issue.Code, issue.Severity, issue.Fidelity = ConversionRejected, SeverityError, "rejected"
		return IssuesError([]ConversionIssue{issue})
	}
	sink.Add(issue)
	return nil
}

// --- continuation_digest.go ---

type ContinuationHistoryDigest struct {
	mac      hash.Hash
	hasParts bool
}

// NewHistoryDigest starts a keyed history accumulator without exposing its key.
func (codec *ContinuationCodec) NewHistoryDigest() *ContinuationHistoryDigest {
	return &ContinuationHistoryDigest{mac: hmac.New(sha256.New, codec.key)}
}

// Append adds one unchanged semantic node's role and digest in wire order.
func (digest *ContinuationHistoryDigest) Append(role, node string) {
	if digest.hasParts {
		_, _ = digest.mac.Write([]byte{'\n'})
	}
	_, _ = digest.mac.Write([]byte(role))
	_, _ = digest.mac.Write([]byte{':'})
	_, _ = digest.mac.Write([]byte(node))
	digest.hasParts = true
}

// Sum returns the current prefix in the same form as ContinuationCodec.Digest.
func (digest *ContinuationHistoryDigest) Sum() string {
	var sum [sha256.Size]byte
	return hex.EncodeToString(digest.mac.Sum(sum[:0]))
}

// --- continuation_event.go ---

type continuationEntity struct {
	binding      *ContinuationBinding
	key, digest  string
	isComplete   bool
	isChanged    bool
	isRecovering bool
}

type continuationEventObservation struct {
	original Event
	entity   *continuationEntity
}

func (observation *continuationEventObservation) unchanged(document any) bool {
	event, ok := document.(*Event)
	return ok && sameContinuationEvent(observation.original, *event)
}

func (collector *ResponseCollector) completeContinuation(entity *continuationEntity, node Node) error {
	if entity.isComplete {
		return nil
	}
	var digest string
	if HasContinuationState(node) {
		digest = ContinuationNodeDigest(node)
	}
	if err := collector.checkRetainedBytes(collector.bytes + len(digest)); err != nil {
		collector.failure = err
		return err
	}
	collector.proofBytes += len(digest)
	collector.bytes += len(digest)
	collector.retention.commit(collector.ownedItems(), collector.bytes)
	entity.digest, entity.isComplete = digest, true
	return nil
}

// BindContinuationEvent associates an already consumed source event with the
// collector's entity. Call it after capturing any newly completed nodes.
func (collector *ResponseCollector) BindContinuationEvent(event Event, binding *ContinuationBinding) (Event, error) {
	entity, err := collector.bindContinuationItem(event.itemInput(), binding)
	if err != nil {
		return Event{}, err
	}
	event.continuation = entity
	return event, nil
}

func (collector *ResponseCollector) bindContinuationItem(event streamItemInput, binding *ContinuationBinding) (*continuationEntity, error) {
	if binding == nil {
		return nil, nil
	}
	if collector.failure != nil {
		return nil, collector.failure
	}
	if event.Type == ResponseFinished {
		for _, position := range collector.items {
			if entity := position.continuation; entity != nil && !entity.isComplete {
				if err := collector.completeContinuation(entity, *collector.item(entity.key)); err != nil {
					return nil, err
				}
			}
		}
		return nil, nil
	}
	switch event.Type {
	case ItemStarted, ItemDelta, ItemSnapshot, ItemFinished:
	default:
		return nil, nil
	}
	key, err := event.key(collector.replay.identities)
	if err != nil {
		panic("consumed continuation event lost its item identity")
	}
	position := collector.items[key]
	if position.collection != "" {
		key = position.parent
		position = collector.items[key]
	}
	if collector.replay.items[key].kind == MessageNode {
		return nil, nil
	}
	if position.continuation == nil {
		position.continuation = &continuationEntity{binding: binding, key: key}
		collector.items[key] = position
	}
	return position.continuation, nil
}

func sameContinuationEvent(left, right Event) bool {
	return sameContinuationItem(left.itemInput(), right.itemInput())
}

func sameContinuationItem(left, right streamItemInput) bool {
	if left.Index == nil || right.Index == nil {
		if left.Index != right.Index {
			return false
		}
	} else if *left.Index != *right.Index {
		return false
	}
	// Response identity is a target presentation decision; item identity and
	// parent/index associations still bind this event to its collected content.
	sameCollection := left.Collection == right.Collection || (left.Collection == "summary" && right.Collection == "reasoning_content")
	return left.Type == right.Type && sameCollection &&
		equalValues(left.ItemID, right.ItemID) && equalValues(left.ParentID, right.ParentID) &&
		equalValues(left.CallID, right.CallID) && equalValues(left.Delta, right.Delta) &&
		sameContinuationNode(left.Item, right.Item)
}

// Presentation IDs, provenance and removed protected resources are excluded by
// ContinuationNodeDigest. Compare remaining fields without encoding prefixes.
func sameContinuationNode(left, right *Node) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if sameContinuationNodeExact(left, right) {
		return true
	}
	if projected, ok := ProjectedSummaryReasoningNode(*left); ok {
		projected.Metadata = left.Metadata
		return sameContinuationNodeExact(&projected, right)
	}
	return false
}

func sameContinuationNodeExact(left, right *Node) bool {
	a, b := CanonicalReasoning(*left), CanonicalReasoning(*right)
	normalizeContinuationReasoningPayload(&a)
	normalizeContinuationReasoningPayload(&b)
	if a.Kind != b.Kind || a.ReasoningForm != b.ReasoningForm ||
		!equalValues(a.Payload, b.Payload) || !equalValues(a.CallID, b.CallID) || !equalValues(a.Name, b.Name) {
		return false
	}
	if a.Input == nil || b.Input == nil {
		if a.Input != b.Input {
			return false
		}
	} else if a.Input.Kind != b.Input.Kind || !equalValues(a.Input.Value, b.Input.Value) {
		return false
	}
	if !slices.EqualFunc(a.Metadata, b.Metadata, func(x, y ResponseMetadata) bool {
		isEqual := equalValues(x.Value, y.Value) && equalValues(x.References, y.References)
		x.Value, y.Value, x.References, y.References = Value{}, Value{}, Value{}, Value{}
		return isEqual && x == y
	}) {
		return false
	}
	equalNode := func(x, y Node) bool { return sameContinuationNode(&x, &y) }
	return slices.EqualFunc(a.Children, b.Children, equalNode) &&
		(a.ReasoningContent == nil) == (b.ReasoningContent == nil) && slices.EqualFunc(a.ReasoningContent, b.ReasoningContent, equalNode)
}

// --- continuation_input.go ---

type continuationSelection struct{ token, source, remove string }
type continuationInput struct {
	compiled   *Compiled
	input      Value
	selections []continuationSelection
	removals   map[string]bool
}

// CheckRequestWireContinuations rejects wire edits that alter authored carrier
// selections, including edits to the semantic item that contains the token.
func (compiled *Compiled) CheckRequestWireContinuations(ctx context.Context, before, after Value, options EvaluationContext) error {
	if before == after {
		return ctx.Err()
	}
	original, _, err := compiled.ExtractContinuations(ctx, before, options)
	if err != nil {
		return err
	}
	changed, _, err := compiled.ExtractContinuations(ctx, after, options)
	if err != nil {
		return err
	}
	prior, current := original.continuationInput, changed.continuationInput
	if prior == nil && current == nil {
		return nil
	}
	rejected := func() error {
		return operationMetadataError("/continuation", "request wire changed the selected continuation carriers")
	}
	if prior == nil || current == nil || prior.compiled != current.compiled || !slices.Equal(prior.selections, current.selections) {
		return rejected()
	}
	for _, carrier := range current.selections {
		pointer := mustContinuationPointer(carrier.remove)
		left, err := readValuePointer(before, pointer)
		if err != nil {
			return err
		}
		right, err := readValuePointer(after, pointer)
		if err != nil {
			return err
		}
		if !equalValues(left, right) {
			return rejected()
		}
	}
	return ctx.Err()
}

// ExtractContinuations selects reserved carrier locations without editing the
// input. The returned context keeps original provenance through request decoding.
func (compiled *Compiled) ExtractContinuations(ctx context.Context, wire Value, options EvaluationContext) (EvaluationContext, []string, error) {
	options = options.withInputView(wire)
	if compiled.packagePlan.continuation == nil || !compiled.packagePlan.continuation.extract.isBound() {
		return options, nil, nil
	}
	ctx = withDocumentMetrics(ctx, wire.Len())
	view := options.inputView
	if !view.continuationChecked || view.continuationCompiled != compiled {
		view.observe(ctx, DecodeRequest, "producer")
		if validator, ok := compiled.wireContracts[DecodeRequest].contextValidator.(*specWireValidator); ok && options.wireValidation != nil {
			view.primeWireShape(ctx, validator.schema, compiled.RequestLimits(ctx))
		}
		if err := view.checkResources(ctx, wire, compiled.RequestLimits(ctx), "continuation_input"); err != nil {
			return options, nil, resourceIssue(err, compiled.identity, DecodeRequest, "decode.request")
		}
		if err := compiled.validateWireInputView(ctx, DecodeRequest, view, compiled.RequestLimits(ctx), compiled.wireContracts[DecodeRequest]); err != nil {
			return options, nil, err
		}
		plan := compiled.packagePlan.continuation
		state := evaluation{ctx: ctx, input: wire, root: wire, inputView: view, valueReader: &view.borrowed, objectReader: view.objectReader(), budget: &evaluationBudget{limits: compiled.RequestLimits(ctx), stepLimit: compiled.limits.Nodes}, capture: &nativeCaptureState{source: Provenance{Protocol: compiled.identity, Direction: DecodeRequest, Scope: options.Scope}}}
		state.observeDocument(ctx, DecodeRequest)
		output, err := plan.extract.build(state)
		if err != nil {
			return options, nil, compiled.mappingError(DecodeRequest, err)
		}
		if err := checkPlannedOutputLimits(output, compiled.RequestLimits(ctx), "continuation_selection"); err != nil {
			return options, nil, err
		}
		selection, err := compiled.readContinuationSelectionsWithin(wire, output.output, &view.borrowed, view.objectReader())
		if err != nil {
			return options, nil, compiled.mappingError(DecodeRequest, err)
		}
		view.continuation, view.continuationChecked, view.continuationCompiled = selection, true, compiled
	}
	options.continuationInput = view.continuation
	if view.continuation == nil {
		return options, nil, nil
	}
	tokens := make([]string, len(view.continuation.selections))
	for i, selected := range view.continuation.selections {
		tokens[i] = selected.token
	}
	return options, tokens, nil
}

func (compiled *Compiled) readContinuationSelectionsWithin(wire Value, output JSONOutput, reader *valueReader, objects *planObjectReader) (*continuationInput, error) {
	items, err := plannedArrayItems(output)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) > compiled.limits.StateItems {
		return nil, resourceFailure("continuation_selection", "items", compiled.limits.StateItems, len(items))
	}
	selection := &continuationInput{compiled: compiled, input: wire, removals: map[string]bool{}}
	seen := map[string]bool{}
	bytes := 0
	for _, item := range items {
		fields, err := plannedObjectFields(item)
		if err != nil {
			return nil, err
		}
		var token Value
		var source, remove Provenance
		for _, field := range fields {
			switch field.key {
			case "token":
				if err := assignCoreValue(field.value, &token, reader); err != nil {
					return nil, err
				}
			case "source", "remove":
				if field.value.node == nil || field.value.node.origin != capturedProvenanceOrigin {
					return nil, fmt.Errorf("continuation selection requires original wire provenance")
				}
				target := &source
				if field.key == "remove" {
					target = &remove
				}
				if err := writeCoreProvenance(field.value, target, reader); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("unknown continuation selection field %q", field.key)
			}
		}
		if source.Protocol != compiled.identity || remove.Protocol != compiled.identity || remove.Path == "" || source.Path != remove.Path && !strings.HasPrefix(source.Path, remove.Path+"/") {
			return nil, fmt.Errorf("continuation removal must contain its proven token location")
		}
		original, err := readValuePointerWithObjectReader(wire, mustContinuationPointer(source.Path), reader, objects)
		if err != nil || !equalValues(original, token) {
			return nil, fmt.Errorf("continuation token changed from its original location")
		}
		text, err := readString(token)
		if err != nil || !strings.HasPrefix(text, ContinuationPrefix) || seen[source.Path] {
			return nil, fmt.Errorf("invalid or repeated reserved continuation token")
		}
		seen[source.Path] = true
		bytes += len(text)
		if bytes > compiled.limits.BufferBytes {
			return nil, resourceFailure("continuation_selection", "bytes", compiled.limits.BufferBytes, bytes)
		}
		selection.selections = append(selection.selections, continuationSelection{strings.Clone(text), source.Path, remove.Path})
		selection.removals[remove.Path] = true
	}
	return selection, nil
}

func mustContinuationPointer(path string) []string {
	pointer, err := parsePointer(path)
	if err != nil {
		panic("captured continuation path is invalid")
	}
	return pointer
}

func isCarrierAt(operand *expressionOperands, state evaluation) (plannedOutput, error) {
	location := operand.nativeReadLocation(state.capture)
	if !location.isWire {
		return plannedOutput{}, fmt.Errorf("carrier selection requires an original wire location")
	}
	selection := state.runtime.continuationInput
	return plannedLeaf(coreBoolean(selection != nil && selection.removals[location.path])), nil
}

// AcceptContinuations completes the host's authentication boundary after every
// selected token has passed ownership, scope and history checks.
func (request *Request) AcceptContinuations(tokens []string) error {
	input := request.continuationInput
	if input == nil {
		if len(tokens) == 0 {
			return nil
		}
		return operationMetadataError("/continuation", "request has no selected continuation tokens")
	}
	if len(tokens) != len(input.selections) {
		return operationMetadataError("/continuation", "authentication did not cover every selected token")
	}
	for i, token := range tokens {
		if token != input.selections[i].token {
			return operationMetadataError("/continuation", "authentication tokens differ from the decoded request")
		}
	}
	request.continuationsAccepted = true
	return nil
}

func (input *continuationInput) strip(ctx context.Context, value Value, path string, limits Limits) (Value, error) {
	if input == nil {
		return value, nil
	}
	paths := []string{}
	for remove := range input.removals {
		if path == "" {
			paths = append(paths, remove)
		} else if strings.HasPrefix(remove, path+"/") {
			paths = append(paths, strings.TrimPrefix(remove, path))
		}
	}
	if len(paths) == 0 {
		return value, nil
	}
	sort.Slice(paths, func(i, j int) bool {
		left, right := mustContinuationPointer(paths[i]), mustContinuationPointer(paths[j])
		for k := 0; k < min(len(left), len(right)); k++ {
			if left[k] == right[k] {
				continue
			}
			a, ea := strconv.Atoi(left[k])
			b, eb := strconv.Atoi(right[k])
			if ea == nil && eb == nil {
				return a > b
			}
			return left[k] > right[k]
		}
		return len(left) > len(right)
	})
	if err := ctx.Err(); err != nil {
		return Value{}, err
	}
	mutations := make([]Mutation, len(paths))
	for i, path := range paths {
		mutations[i] = Mutation{Op: DeleteValue, Path: path}
	}
	return ApplyMutations(value, mutations, limits)
}

func (request *Request) inheritContinuations(source *Request) {
	request.continuationInput, request.continuationsAccepted = source.continuationInput, source.continuationsAccepted
}

func (input *continuationInput) containsRemoval(path string) bool {
	for remove := range input.removals {
		if path == "" || remove == path || strings.HasPrefix(remove, path+"/") {
			return true
		}
	}
	return false
}

// --- continuation_node_digest.go ---

const continuationProjectionMinBytes = 2 << 10

func hasLargeContinuationPayload(node *Node) bool {
	if node.Payload.Len() >= continuationProjectionMinBytes || node.Input != nil && node.Input.Value.Len() >= continuationProjectionMinBytes {
		return true
	}
	for index := range node.Children {
		if hasLargeContinuationPayload(&node.Children[index]) {
			return true
		}
	}
	for index := range node.ReasoningContent {
		if hasLargeContinuationPayload(&node.ReasoningContent[index]) {
			return true
		}
	}
	for _, metadata := range node.Metadata {
		if metadata.Value.Len() >= continuationProjectionMinBytes {
			return true
		}
	}
	return false
}

// The digest consumes the same ordered Core projection as ordinary encoding,
// but never needs ownership of a complete serialized media/history document.
func hashContinuationNode(node Node) string {
	cache := &semanticCache{limits: DefaultLimits()}
	output, err := readCoreNode(node, nil, cache)
	retainContinuationLeaves(cache)
	parts := jsonOutputParts{cache: cache}
	if err != nil || parts.prepare(context.Background(), output) != nil {
		// The existing API hashes the absent result when Core encoding fails.
		return hashValue(Value{})
	}
	var sum [sha256.Size]byte
	if parts.bytes <= valueHashChunkBytes {
		buffer := make([]byte, parts.bytes)
		offset := 0
		for index := range parts.count {
			offset += copy(buffer[offset:], parts.readPart(index))
		}
		sum = sha256.Sum256(buffer)
	} else {
		sum = hashContinuationParts(&parts)
	}
	return hex.EncodeToString(sum[:])
}

// Projection has finished: the hash consumes only its normalized leaves. Keep
// their existing facts instead of scanning an expanded escaped string again.
// This cache is private to the digest and contains no semantic meter results.
func retainContinuationLeaves(cache *semanticCache) {
	cache.retainedBytes = 0
	for index := range cache.inlineCount {
		entry := &cache.inline[index]
		entry.value = spanIdentity(entry.entry.normalized.raw)
		cache.retainedBytes += entry.value.bytes
	}
	for source, entry := range cache.entries {
		target := spanIdentity(entry.normalized.raw)
		if source != target {
			delete(cache.entries, source)
			cache.entries[target] = entry
		}
	}
	for value := range cache.entries {
		cache.retainedBytes += value.bytes
	}
}

func hashContinuationParts(parts *jsonOutputParts) [sha256.Size]byte {
	digest := sha256.New()
	var buffer [valueHashChunkBytes]byte
	for index := range parts.count {
		part := parts.readPart(index)
		for len(part) > 0 {
			n := copy(buffer[:], part)
			_, _ = digest.Write(buffer[:n])
			part = part[n:]
		}
	}
	var sum [sha256.Size]byte
	digest.Sum(sum[:0])
	return sum
}

// --- continuation_verification.go ---

const continuationPreviewKeyBytes = 32

func randBytesForPreview() []byte {
	key := make([]byte, continuationPreviewKeyBytes)
	_, _ = rand.Read(key)
	return key
}

// prepareContinuationEvidence uses the production seal/open/restore path. The
// returned binding still requires actual carrier rendering and final validation.
func prepareContinuationEvidence(ctx context.Context, conversion *CompiledConversion, target *Compiled, phase ConversionPhase, nodes []Node, route ConversionContext) (ConversionContext, error) {
	evidence, err := newContinuationEvidence(conversion, target, phase, route)
	if err != nil || evidence == nil {
		return route, err
	}
	if err := evidence.capture(ctx, nodes); err != nil {
		evidence.binding.Release()
		return route, err
	}
	return route.WithContinuation(evidence.binding, route.requireContinuation), nil
}

type continuationEvidence struct {
	conversion *CompiledConversion
	phase      ConversionPhase
	route      ConversionContext
	codec      *ContinuationCodec
	binding    *ContinuationBinding
}

func newContinuationEvidence(conversion *CompiledConversion, target *Compiled, phase ConversionPhase, route ConversionContext) (*continuationEvidence, error) {
	if conversion == nil || conversion.Policy.Continuation == nil || !conversion.HasContinuationRecovery(phase, route) {
		return nil, nil
	}
	settings := conversion.Policy.Continuation
	binding, err := target.BindContinuation(controlDirection(phase, false), route.Source, route.Scope, settings.ClientCarrier)
	if err != nil {
		return nil, err
	}
	codec, err := NewContinuationCodec(randBytesForPreview())
	if err != nil {
		binding.Release()
		return nil, err
	}
	return &continuationEvidence{conversion, phase, route, codec, binding}, nil
}

func (evidence *continuationEvidence) capture(ctx context.Context, nodes []Node) error {
	for _, node := range nodes {
		needsRecovery, err := evidence.conversion.NeedsContinuationRecovery(ctx, evidence.phase, node, evidence.route)
		if err != nil {
			return err
		}
		if needsRecovery {
			if err := evidence.captureNode(node); err != nil {
				return err
			}
		}
		if err := evidence.capture(ctx, node.Children); err != nil {
			return err
		}
		if err := evidence.capture(ctx, node.ReasoningContent); err != nil {
			return err
		}
	}
	return nil
}

func (evidence *continuationEvidence) captureNode(node Node) error {
	digest := ContinuationNodeDigest(node)
	hasEvidence := true
	for _, resource := range node.Resources {
		if IsContinuationResource(resource) && evidence.binding.resources[digest+":"+ContinuationResourceKey(resource)] == nil {
			hasEvidence = false
		}
	}
	if hasEvidence {
		return nil
	}
	route := evidence.route
	record := ContinuationRecord{Version: 1, ID: "offline-" + strconv.Itoa(len(evidence.binding.entries)), Owner: "offline", Protocol: route.Source, Scope: route.Scope, Digest: digest, Node: node, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	limit := evidence.conversion.Policy.Continuation.RecordBytes
	sealed, err := evidence.codec.SealState(record, limit)
	if err != nil {
		return err
	}
	opened, err := evidence.codec.Open(sealed.Token(), limit)
	if err != nil {
		return err
	}
	restored := node
	restored.Resources = slices.DeleteFunc(slices.Clone(node.Resources), IsContinuationResource)
	if err := RestoreContinuation(&restored, opened, record.Owner, route.Scope, route.Source); err != nil {
		return err
	}
	return evidence.binding.Append(sealed)
}
