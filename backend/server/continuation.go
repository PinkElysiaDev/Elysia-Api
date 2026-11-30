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
	parentNodes                      []protocol.Node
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

func (g *gatewayContinuation) prepareParentNodes(nodes iter.Seq[protocol.Node]) {
	if g == nil || g.codec == nil || !g.settings.ClientCarrier && !(g.settings.Persist && g.session != "") {
		return
	}
	if !g.conversion.HasContinuationRecovery(g.phase, g.route) {
		return
	}
	if g.parent == "" {
		g.parent = g.historyDigestNodes(nodes)
	}
}

func (g *gatewayContinuation) prepareParentNodesSlice(nodes []protocol.Node) {
	if g == nil || g.codec == nil || !g.settings.ClientCarrier && !(g.settings.Persist && g.session != "") {
		return
	}
	if g.parent == "" && len(nodes) > 0 {
		g.parentNodes = nodes
	}
}

// retainsParentNodes reports whether the client's request history is still held
// for a later parent digest. An owned conversion would rewrite that history.
func (g *gatewayContinuation) retainsParentNodes() bool {
	return g != nil && len(g.parentNodes) != 0
}

func (g *gatewayContinuation) ensureParent() {
	if g == nil || g.parent != "" || len(g.parentNodes) == 0 {
		return
	}
	if !g.conversion.HasContinuationRecovery(g.phase, g.route) {
		g.parentNodes = nil
		return
	}
	g.parent = g.historyDigestNodes(slices.Values(g.parentNodes))
	g.parentNodes = nil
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
	var parts []string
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
				parts = append(parts, role+":"+protocol.ContinuationNodeDigest(n))
			}
		}
	}
	visit(nodes, "")
	return g.codec.Digest(strings.Join(parts, "\n"))
}

func (s *Server) restoreGatewayContinuation(ctx context.Context, g *gatewayContinuation, request *protocol.Request, tokens []string, history *continuationHistory) error {
	if g == nil {
		return nil
	}
	if err := s.restoreContinuationRegions(ctx, g, slices.Values(request.Content), func(edit func(int, *protocol.Node) error) error {
		for index := range request.Content {
			if err := edit(index, &request.Content[index]); err != nil {
				return err
			}
		}
		return nil
	}, tokens, history); err != nil {
		return err
	}
	return request.AcceptContinuations(tokens)
}

func (s *Server) restoreContinuationRegions(ctx context.Context, g *gatewayContinuation, nodes iter.Seq[protocol.Node], editRoots func(func(int, *protocol.Node) error) error, tokens []string, history *continuationHistory) error {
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
	if err := history.prepareRegions(ctx, nodes); err != nil {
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
			if r.Digest == digest && (byCall || r.Ordinal == position) && r.Parent == parent {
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
			g.restored[digest] = true
			used[matches[0].ID] = true
		}
		return nil
	}
	// Contiguous assistant output items form one turn in both Messages and
	// Responses. Parallel calls share a parent but have distinct ordinals.
	parent := ""
	ordinal := 0
	inAssistant := false
	if err := editRoots(func(index int, node *protocol.Node) error {
		var role string
		_ = node.Role.Decode(&role)
		if node.Kind == protocol.ToolCallNode || node.Kind == protocol.ReasoningNode {
			role = "assistant"
		}
		if role != "assistant" {
			inAssistant = false
			return nil
		}
		if !inAssistant {
			parent = parents[index]
			ordinal = 0
			inAssistant = true
		}
		return visit(node, history.nodes[index], parent, &ordinal)
	}); err != nil {
		return err
	}
	for _, r := range records {
		if !used[r.ID] {
			return g.recoveryFailure("authenticated continuation no longer matches an unchanged history node, position and parent")
		}
	}
	g.parent = parents[len(parents)-1]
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
	nodes []continuationHistoryNode
	parts []continuationHistoryPart
	ends  []int
}

type continuationHistoryNode struct {
	digest   string
	children []continuationHistoryNode
}

type continuationHistoryPart struct{ role, digest string }

func (history *continuationHistory) prepare(ctx context.Context, nodes []protocol.Node) error {
	return history.prepareRegions(ctx, slices.Values(nodes))
}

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
	g.ensureParent()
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
