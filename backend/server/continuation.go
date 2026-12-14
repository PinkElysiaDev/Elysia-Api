package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// --- continuation.go ---

type gatewayContinuation struct {
	binding                          *protocol.ContinuationBinding
	phase                            protocol.ConversionPhase
	codec                            *protocol.ContinuationCodec
	token                            string
	ownerReady                       bool
	owner, session, parent, scopeKey string
	scope                            protocol.Scope
	identity                         protocol.Identity
	settings                         protocol.ContinuationSettings
	strict                           bool
	requireCarrier                   bool
	conversion                       *protocol.CompiledConversion
	route                            protocol.ConversionContext
	restored                         map[string]bool
	sink                             *protocol.DiagnosticSink
}

func newContinuationOwner(codec *protocol.ContinuationCodec, token string, plan *gatewayPlan, candidate gatewayCandidate, sink *protocol.DiagnosticSink) *gatewayContinuation {
	return &gatewayContinuation{
		codec:    codec,
		token:    token,
		session:  plan.session,
		scope:    candidate.scope,
		identity: candidate.compiled.Identity(),
		settings: *candidate.conversion.Policy.Continuation,
		strict:   candidate.conversion.Policy.Mode == "strict",
		sink:     sink,
	}
}

func (g *gatewayContinuation) ensureOwnerScope() {
	if g.ownerReady || g.codec == nil {
		return
	}
	sum := sha256.Sum256([]byte(g.token))
	g.owner = g.codec.Digest(hex.EncodeToString(sum[:]))
	scopeValue, _ := protocol.EncodeValue(g.scope)
	g.scopeKey = g.codec.Digest(scopeValue.JSONString())
	g.ownerReady = true
}

func (g *gatewayContinuation) needsRecovery(tokens []string) bool {
	return g != nil && (len(tokens) > 0 || g.codec != nil && g.settings.Persist && g.session != "")
}

// takeParentDigest records the digest of the client's request history while the
// request is still the client's. A single-candidate conversion may adopt and
// rewrite the request in place, and the engine must not see the caller read it
// afterwards, so the digest is taken here rather than from retained nodes.
func (g *gatewayContinuation) takeParentDigest(nodes []protocol.Node) {
	g.takeParentDigestWithHistory(nodes, nil)
}

func (g *gatewayContinuation) takeParentDigestWithHistory(nodes []protocol.Node, history *continuationHistory) {
	if g == nil || g.parent != "" || len(nodes) == 0 {
		return
	}
	if g.codec == nil || !g.settings.ClientCarrier && !(g.settings.Persist && g.session != "") {
		return
	}
	// Without response recovery for this route no captured node ever asks for
	// the parent, and hashing the history would be wasted work.
	if !g.conversion.HasContinuationRecovery(g.phase, g.route) {
		return
	}
	if history != nil && history.parentDigest != "" && history.parentCodec == g.codec {
		g.parent = history.parentDigest
		return
	}
	digest := g.historyDigestNodes(slices.Values(nodes))
	g.parent = digest
	if history != nil {
		history.parentDigest = digest
		history.parentCodec = g.codec
	}
}

func (g *gatewayContinuation) warning(reason string) error {
	issue := protocol.ConversionIssue{Code: protocol.ContinuationUnavailable, Severity: protocol.SeverityWarning, Protocol: g.identity, Stage: "continuation", Path: "/continuation", Reason: reason}
	if g.strict {
		issue.Severity = protocol.SeverityError
		return protocol.IssuesError([]protocol.ConversionIssue{issue})
	}
	g.sink.Add(issue)
	return nil
}

// A recognized package carrier is an authenticated input, never a lossy hint.
func (g *gatewayContinuation) recoveryFailure(reason string) error {
	return protocol.IssuesError([]protocol.ConversionIssue{{Code: protocol.ContinuationUnavailable, Severity: protocol.SeverityError, Protocol: g.identity, Stage: "continuation", Path: "/continuation", Reason: reason}})
}

func (g *gatewayContinuation) historyDigestNodes(nodes iter.Seq[protocol.Node]) string {
	digest := g.codec.NewHistoryDigest()
	var visit func(iter.Seq[protocol.Node], string)
	visit = func(nodes iter.Seq[protocol.Node], role string) {
		for n := range nodes {
			if n.Kind == protocol.MessageNode {
				r := role
				_ = n.Role.Decode(&r)
				visit(slices.Values(n.Children), r)
			} else {
				if n.Kind == protocol.ToolCallNode {
					role = "assistant"
				}
				if n.Kind == protocol.ToolResultNode {
					role = "tool"
				}
				digest.Append(role, protocol.ContinuationNodeDigest(n))
			}
		}
	}
	visit(nodes, "")
	return digest.Sum()
}

func (s *Server) restoreGatewayContinuation(ctx context.Context, g *gatewayContinuation, request *protocol.Request, tokens []string, history *continuationHistory) error {
	if g == nil {
		return nil
	}
	if err := s.restoreContinuationRegions(ctx, g, &request.Content, tokens, history); err != nil {
		return err
	}
	return request.AcceptContinuations(tokens)
}

type assistantTurnSpan struct {
	parent     string
	startIndex int
	endIndex   int
	isMessage  bool
}

func (s *Server) restoreContinuationRegions(ctx context.Context, g *gatewayContinuation, content *[]protocol.Node, tokens []string, history *continuationHistory) error {
	if !g.needsRecovery(tokens) {
		return nil
	}
	if g.codec == nil {
		return g.recoveryFailure("continuation recovery requires the configured master key")
	}
	g.ensureOwnerScope()
	if g.restored == nil {
		g.restored = map[string]bool{}
	}
	var records []protocol.ContinuationRecord
	used := map[string]bool{}
	for _, token := range tokens {
		r, err := g.codec.Open(token, g.settings.RecordBytes)
		if err != nil {
			return g.recoveryFailure(err.Error())
		}
		if r.Session != g.session || r.Owner != g.owner || !protocol.CheckScope(r.Scope, g.scope) {
			return g.recoveryFailure("continuation session, owner or upstream scope differs")
		}
		records = append(records, r)
	}
	if history == nil {
		history = &continuationHistory{}
	}
	if err := history.prepareRegions(ctx, slices.Values(*content)); err != nil {
		return err
	}
	parents := history.parents(g.codec)
	var visit func(*protocol.Node, continuationHistoryNode, string, *int) error
	visit = func(n *protocol.Node, history continuationHistoryNode, parent string, ordinal *int) error {
		if n.Kind == protocol.MessageNode {
			var role string
			_ = n.Role.Decode(&role)
			if role != "assistant" {
				return nil
			}
			for index := range n.Children {
				if err := visit(&n.Children[index], history.children[index], parent, ordinal); err != nil {
					return err
				}
			}
			return nil
		}
		position := *ordinal
		*ordinal++
		digest := history.digest
		// Tool identity and arguments are in the authenticated digest. Clients
		// may insert a null/empty text block before a tool; that changes only its
		// display position. Text and media still require the exact ordinal.
		byCall := n.Kind == protocol.ToolCallNode && !n.CallID.IsZero() && !n.CallID.IsNull()
		matches := []protocol.ContinuationRecord{}
		for _, r := range records {
			if protocol.ContinuationRecordMatchesDigest(r, digest) && (byCall || r.Ordinal == position) && r.Parent == parent {
				matches = append(matches, r)
			}
		}
		if len(matches) == 0 && g.settings.Persist && g.session != "" {
			values, err := s.store.FindContinuation(ctx, storage.StoredContinuation{Owner: g.owner, Session: g.session, ScopeKey: g.scopeKey, Parent: parent, Ordinal: position, MatchToolCall: byCall, Digest: g.codec.Digest(digest)})
			if err != nil {
				if e := g.warning("persistent continuation lookup failed"); e != nil {
					return e
				}
			}
			for _, value := range values {
				r, e := g.codec.Open(value, g.settings.RecordBytes)
				if e == nil {
					matches = append(matches, r)
				}
			}
		}
		if len(matches) > 1 {
			return g.recoveryFailure("continuation association is ambiguous")
		}
		if len(matches) == 1 {
			if matches[0].Session != g.session {
				return g.recoveryFailure("continuation session differs")
			}
			if err := protocol.RestoreContinuation(n, matches[0], g.owner, g.scope, g.identity); err != nil {
				return g.recoveryFailure(err.Error())
			}
			g.restored[matches[0].Digest] = true
			used[matches[0].ID] = true
		}
		return nil
	}
	// Contiguous assistant output items form one turn in both Messages and
	// Responses. Parallel calls share a parent but have distinct ordinals.
	parent := ""
	ordinal := 0
	inAssistant := false
	var turns []assistantTurnSpan
	for index := range *content {
		node := &(*content)[index]
		var role string
		_ = node.Role.Decode(&role)
		if node.Kind == protocol.ToolCallNode || node.Kind == protocol.ReasoningNode {
			role = "assistant"
		}
		if role != "assistant" {
			inAssistant = false
			continue
		}
		if !inAssistant {
			parent = parents[index]
			ordinal = 0
			inAssistant = true
			turns = append(turns, assistantTurnSpan{
				parent:     parent,
				startIndex: index,
				endIndex:   index + 1,
				isMessage:  node.Kind == protocol.MessageNode,
			})
		} else {
			turns[len(turns)-1].endIndex = index + 1
		}
		if err := visit(node, history.nodes[index], parent, &ordinal); err != nil {
			return err
		}
	}
	if err := coalesceSplitReasoningContinuations(g, content, turns, records, used); err != nil {
		return err
	}
	if err := reinsertEmptyReasoningContinuations(g, content, turns, records, used); err != nil {
		return err
	}
	for _, r := range records {
		if !used[r.ID] {
			return g.recoveryFailure("authenticated continuation no longer matches an unchanged history node, position and parent")
		}
	}
	g.parent = parents[len(parents)-1]
	history.parentDigest = g.parent
	history.parentCodec = g.codec
	return nil
}

func isPlainReasoningFragment(node protocol.Node) (string, bool) {
	if node.Kind != protocol.ReasoningNode || protocol.HasContinuationState(node) || len(node.Children) > 0 || len(node.ReasoningContent) > 0 {
		return "", false
	}
	if node.Payload.IsZero() {
		return "", true
	}
	var text string
	if err := node.Payload.Decode(&text); err != nil {
		return "", false
	}
	return text, true
}

func coalesceReasoningSlice(nodes []protocol.Node, record protocol.ContinuationRecord, g *gatewayContinuation) ([]protocol.Node, bool, error) {
	if record.Ordinal < 0 || record.Ordinal >= len(nodes) {
		return nodes, false, nil
	}
	var combined strings.Builder
	end := record.Ordinal
	for end < len(nodes) {
		fragment, ok := isPlainReasoningFragment(nodes[end])
		if !ok {
			break
		}
		combined.WriteString(fragment)
		end++
		if end-record.Ordinal < 2 {
			continue
		}
		reasoningForm := record.Node.ReasoningForm
		if _, isProjectedSummary := protocol.ProjectedSummaryReasoningNode(record.Node); isProjectedSummary {
			reasoningForm = ""
		}
		candidate := protocol.Node{
			Kind:          protocol.ReasoningNode,
			ReasoningForm: reasoningForm,
			Payload:       protocol.StringValue(combined.String()),
		}
		if !protocol.ContinuationRecordMatchesDigest(record, protocol.ContinuationNodeDigest(candidate)) {
			continue
		}
		if err := protocol.RestoreContinuation(&candidate, record, g.owner, g.scope, g.identity); err != nil {
			return nodes, false, g.recoveryFailure(err.Error())
		}
		replaced := make([]protocol.Node, 0, len(nodes)-(end-record.Ordinal)+1)
		replaced = append(replaced, nodes[:record.Ordinal]...)
		replaced = append(replaced, candidate)
		replaced = append(replaced, nodes[end:]...)
		return replaced, true, nil
	}
	return nodes, false, nil
}

// coalesceSplitReasoningContinuations handles streaming clients (such as Gemini
// SSE clients) that echo unmerged thought chunks as adjacent reasoning parts
// without altering any character of the original sealed reasoning text.
func coalesceSplitReasoningContinuations(g *gatewayContinuation, content *[]protocol.Node, turns []assistantTurnSpan, records []protocol.ContinuationRecord, used map[string]bool) error {
	pendingByParent := map[string][]protocol.ContinuationRecord{}
	for _, r := range records {
		if used[r.ID] || r.Node.Kind != protocol.ReasoningNode || !protocol.HasVisibleReasoningPayload(r.Node) {
			continue
		}
		pendingByParent[r.Parent] = append(pendingByParent[r.Parent], r)
	}
	if len(pendingByParent) == 0 {
		return nil
	}
	turnsByParent := map[string]int{}
	for _, turn := range turns {
		turnsByParent[turn.parent]++
	}
	for i := len(turns) - 1; i >= 0; i-- {
		turn := turns[i]
		pending := pendingByParent[turn.parent]
		if len(pending) == 0 {
			continue
		}
		if turnsByParent[turn.parent] > 1 {
			return g.recoveryFailure("continuation association is ambiguous")
		}
		slices.SortFunc(pending, func(a, b protocol.ContinuationRecord) int {
			return a.Ordinal - b.Ordinal
		})
		for _, r := range pending {
			if turn.isMessage {
				msg := &(*content)[turn.startIndex]
				updated, matched, err := coalesceReasoningSlice(msg.Children, r, g)
				if err != nil {
					return err
				}
				if matched {
					msg.Children = updated
					g.restored[r.Digest] = true
					used[r.ID] = true
				}
				continue
			}
			sliceCopy := slices.Clone((*content)[turn.startIndex:turn.endIndex])
			updated, matched, err := coalesceReasoningSlice(sliceCopy, r, g)
			if err != nil {
				return err
			}
			if matched {
				delta := len(sliceCopy) - len(updated)
				*content = slices.Replace(*content, turn.startIndex, turn.endIndex, updated...)
				turns[i].endIndex -= delta
				g.restored[r.Digest] = true
				used[r.ID] = true
			}
		}
	}
	return nil
}

// reinsertEmptyReasoningContinuations restores authenticated empty-payload
// reasoning continuations (such as summarized thinking with signature only or
// encrypted reasoning without visible text) when the client wire format could
// not echo an empty reasoning block.
func reinsertEmptyReasoningContinuations(g *gatewayContinuation, content *[]protocol.Node, turns []assistantTurnSpan, records []protocol.ContinuationRecord, used map[string]bool) error {
	pendingByParent := map[string][]protocol.ContinuationRecord{}
	for _, r := range records {
		if used[r.ID] || r.Node.Kind != protocol.ReasoningNode || protocol.HasVisibleReasoningPayload(r.Node) {
			continue
		}
		pendingByParent[r.Parent] = append(pendingByParent[r.Parent], r)
	}
	if len(pendingByParent) == 0 {
		return nil
	}
	turnsByParent := map[string][]assistantTurnSpan{}
	for _, turn := range turns {
		turnsByParent[turn.parent] = append(turnsByParent[turn.parent], turn)
	}
	// Apply flat root insertions from right to left so earlier indices remain valid.
	slices.SortFunc(turns, func(a, b assistantTurnSpan) int {
		return b.startIndex - a.startIndex
	})
	for _, turn := range turns {
		pending := pendingByParent[turn.parent]
		if len(pending) == 0 {
			continue
		}
		if len(turnsByParent[turn.parent]) > 1 {
			return g.recoveryFailure("continuation association is ambiguous")
		}
		slices.SortFunc(pending, func(a, b protocol.ContinuationRecord) int {
			return a.Ordinal - b.Ordinal
		})
		for _, r := range pending {
			restored, err := protocol.RestoreEmptyReasoningContinuation(r, g.owner, g.scope, g.identity)
			if err != nil {
				return g.recoveryFailure(err.Error())
			}
			if turn.isMessage {
				msg := &(*content)[turn.startIndex]
				insertAt := min(max(r.Ordinal, 0), len(msg.Children))
				msg.Children = slices.Insert(msg.Children, insertAt, restored)
			} else {
				insertAt := min(max(turn.startIndex+r.Ordinal, turn.startIndex), turn.endIndex)
				*content = slices.Insert(*content, insertAt, restored)
				turn.endIndex++
			}
			g.restored[r.Digest] = true
			used[r.ID] = true
		}
		delete(pendingByParent, turn.parent)
	}
	return nil
}

func (s *Server) captureContinuationResponse(ctx context.Context, g *gatewayContinuation, response *protocol.Response) error {
	return s.captureContinuationResponseRegions(ctx, g, slices.Values(response.Content))
}

func (s *Server) captureContinuationResponseRegions(ctx context.Context, g *gatewayContinuation, nodes iter.Seq[protocol.Node]) error {
	if g == nil {
		return nil
	}
	ordinal := 0
	var visit func(iter.Seq[protocol.Node]) error
	visit = func(nodes iter.Seq[protocol.Node]) error {
		for n := range nodes {
			if n.Kind == protocol.MessageNode {
				if err := visit(slices.Values(n.Children)); err != nil {
					return err
				}
			} else {
				if err := s.captureContinuationNode(ctx, g, n, ordinal); err != nil {
					return err
				}
				ordinal++
			}
		}
		return nil
	}
	return visit(nodes)
}

// --- continuation_history.go ---

type continuationHistory struct {
	nodes        []continuationHistoryNode
	parts        []continuationHistoryPart
	ends         []int
	parentDigest string
	parentCodec  *protocol.ContinuationCodec
}

type continuationHistoryNode struct {
	digest   string
	children []continuationHistoryNode
}

type continuationHistoryPart struct{ role, digest string }

func (history *continuationHistory) prepareRegions(ctx context.Context, nodes iter.Seq[protocol.Node]) error {
	if history.nodes != nil {
		return nil
	}
	result := continuationHistory{nodes: []continuationHistoryNode{}}
	var visit func(protocol.Node, string) (continuationHistoryNode, string, error)
	visit = func(node protocol.Node, role string) (continuationHistoryNode, string, error) {
		if err := ctx.Err(); err != nil {
			return continuationHistoryNode{}, role, err
		}
		if node.Kind == protocol.MessageNode {
			childRole := role
			_ = node.Role.Decode(&childRole)
			children := make([]continuationHistoryNode, len(node.Children))
			for index, child := range node.Children {
				var err error
				children[index], childRole, err = visit(child, childRole)
				if err != nil {
					return continuationHistoryNode{}, role, err
				}
			}
			return continuationHistoryNode{children: children}, role, nil
		}
		switch node.Kind {
		case protocol.ToolCallNode:
			role = "assistant"
		case protocol.ToolResultNode:
			role = "tool"
		}
		digest := protocol.ContinuationNodeDigest(node)
		result.parts = append(result.parts, continuationHistoryPart{role, digest})
		return continuationHistoryNode{digest: digest}, role, nil
	}
	role := ""
	for node := range nodes {
		result.ends = append(result.ends, len(result.parts))
		next, nextRole, err := visit(node, role)
		if err != nil {
			return err
		}
		result.nodes = append(result.nodes, next)
		role = nextRole
	}
	result.ends = append(result.ends, len(result.parts))
	*history = result
	return nil
}

func (history *continuationHistory) parents(codec *protocol.ContinuationCodec) []string {
	digest := codec.NewHistoryDigest()
	parents := make([]string, len(history.ends))
	position := 0
	for index, end := range history.ends {
		for ; position < end; position++ {
			part := history.parts[position]
			digest.Append(part.role, part.digest)
		}
		parents[index] = digest.Sum()
	}
	return parents
}

// --- continuation_package.go ---

func (s *Server) newGatewayContinuation(token string, plan *gatewayPlan, candidate gatewayCandidate, options protocol.EvaluationContext, sink *protocol.DiagnosticSink) (*gatewayContinuation, error) {
	conversion := candidate.conversion
	phase, direction := protocol.ConversionResponse, protocol.EncodeResponse
	if plan.operation.Transport != protocol.HTTPJSON {
		phase, direction = protocol.ConversionEvent, protocol.EncodeEvent
	}
	route := candidate.conversionContext(plan.ingress, true).WithOperation(options)
	hasInput := len(plan.carriers) > 0
	hasInputRecovery := conversion.HasContinuationRecovery(protocol.ConversionRequest, candidate.conversionContext(plan.ingress, false).WithOperation(options))
	if hasInput && (conversion.Policy.Continuation == nil || !hasInputRecovery) {
		return nil, gatewayIssue(plan.ingress.Identity(), protocol.ContinuationUnavailable, "/continuation", "authenticated history requires an enabled continuation policy")
	}
	if conversion.Policy.Continuation == nil || !hasInput && !conversion.HasContinuationRecovery(phase, route) {
		return nil, nil
	}
	codec := s.getContinuationCodec()
	g := newContinuationOwner(codec, token, plan, candidate, sink)
	g.phase, g.conversion, g.route = phase, conversion, route
	output := plan.clientOutput()
	g.requireCarrier = output != nil && output.RequireContinuationState
	g.settings.ClientCarrier = g.settings.ClientCarrier && plan.ingress.HasContinuationCarrier(direction)
	var err error
	g.binding, err = plan.ingress.BindContinuation(direction, candidate.compiled.Identity(), candidate.scope, g.settings.ClientCarrier)
	if err != nil {
		return nil, err
	}
	g.route = route.WithContinuation(g.binding, g.requireCarrier)
	return g, nil
}

func (s *Server) captureContinuationNode(ctx context.Context, g *gatewayContinuation, node protocol.Node, ordinal int) error {
	if g == nil || !protocol.HasContinuationState(node) {
		return nil
	}
	needsRecovery, err := g.conversion.NeedsContinuationRecovery(ctx, g.phase, node, g.route)
	if err != nil || !needsRecovery {
		return err
	}
	if g.codec == nil {
		return g.warning("signature recovery requires the configured master key")
	}
	g.ensureOwnerScope()
	if !g.settings.ClientCarrier && !g.settings.Persist {
		return g.warning("signature recovery is disabled")
	}
	digest := protocol.ContinuationNodeDigest(node)
	if g.binding.HasCaptured(ordinal, digest) {
		return nil
	}
	id, err := protocol.NewContinuationID()
	if err != nil {
		return g.warning("could not allocate continuation identity")
	}
	record := protocol.ContinuationRecord{Version: 1, ID: id, Owner: g.owner, Session: g.session, Scope: g.scope, Protocol: g.identity, Parent: g.parent, Ordinal: ordinal, Digest: digest, Node: node, ExpiresAt: time.Now().Unix() + g.settings.RetentionSeconds}
	sealed, err := g.codec.SealState(record, g.settings.RecordBytes)
	if err != nil {
		return g.warning(err.Error())
	}
	if g.settings.Persist && g.session != "" {
		err = s.store.SaveContinuation(ctx, storage.StoredContinuation{ID: id, Owner: g.owner, Session: g.session, ScopeKey: g.scopeKey, Parent: g.parent, Ordinal: ordinal, Digest: g.codec.Digest(digest), Ciphertext: sealed.Token(), ExpiresAt: record.ExpiresAt}, g.settings)
		if err == nil {
			sealed.MarkPersisted()
		} else if g.settings.ClientCarrier {
			g.sink.Add(protocol.ConversionIssue{Code: protocol.ContinuationUnavailable, Severity: protocol.SeverityWarning, Protocol: g.identity, Stage: "continuation", Path: "/continuation/persistence", Reason: "persistent continuation write failed; authenticated client carrier remains available"})
		} else {
			return g.warning("persistent continuation write failed")
		}
	}
	return g.binding.Append(sealed)
}
