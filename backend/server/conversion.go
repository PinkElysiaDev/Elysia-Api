package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/internal/routing"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// --- conversion_policy.go ---

func conversionPolicyRank(selector protocol.ConversionMatch) int {
	if selector.SourceID == "" && selector.TargetID == "" && selector.SourceFamily == "" && selector.TargetFamily == "" && selector.SourceWire == "" && selector.TargetWire == "" {
		return 0
	}
	return 1
}

func resolveGatewayConversion(policies []storage.ConversionPolicyRecord, bindings []storage.ProtocolBinding, ingress, upstream *protocol.Compiled, model config.ModelRef, operation string, transport protocol.Transport) (*protocol.CompiledConversion, error) {
	def, err := pairDefaultLayer(ingress, upstream)
	if err != nil {
		return nil, err
	}
	var layers []protocol.ConversionPolicy
	revisions := make(map[storage.ConversionRevisionKey]protocol.ConversionPolicy, len(policies))
	for _, record := range policies {
		revisions[record.Key()] = record.Policy
	}
	route := protocol.ConversionContext{Source: ingress.Identity(), Target: upstream.Identity(), Model: model.Identifier(), Operation: operation, Transport: transport}
	for rank := 0; rank <= 1; rank++ {
		matched := false
		for _, p := range policies {
			if p.ActiveHash == "" || conversionPolicyRank(p.Selector) != rank || !p.Selector.MatchesContext(route) {
				continue
			}
			if matched {
				return nil, fmt.Errorf("ambiguous active conversion policy")
			}
			matched = true
			layers = append(layers, p.Policy)
		}
	}
	targetProtocolID := upstream.Identity().DefinitionID
	for _, kind := range []string{"source", "model"} {
		for _, b := range bindings {
			if b.Kind != kind || b.SourceID != model.SourceID || b.Conversion == nil {
				continue
			}
			if kind == "model" && b.ModelID != model.ID {
				continue
			}
			if kind == "source" && b.Binding.ProtocolID != "" && b.Binding.ProtocolID != targetProtocolID {
				continue
			}
			selection := b.Conversion
			if selection.PolicyID != "" {
				policy, exists := revisions[storage.ConversionRevisionKey{ID: selection.PolicyID, Hash: selection.RevisionHash}]
				if !exists {
					return nil, fmt.Errorf("conversion policy revision is unavailable: %s", selection.PolicyID)
				}
				layers = append(layers, policy)
			}
			if selection.Overrides != nil {
				layer := *selection.Overrides
				layer.ID = kind + "-override"
				layers = append(layers, layer)
			}
		}
	}
	return resolveLayeredConversion(ingress, upstream, def, layers)
}

// Resolving a conversion costs a few milliseconds, and startup resolves one per
// ingress protocol × model × operation to check binding evidence. The result
// depends only on the two packages and the selected policy layers, so equal
// layer lists share one compiled conversion.
var (
	gatewayConversionMemoMu sync.RWMutex
	gatewayConversionMemo   = map[[32]byte]*protocol.CompiledConversion{}
)

const gatewayConversionMemoCapacity = 256

// A pair's default policy is a pure function of the two compiled documents:
// counting operations compile their own programs under one package hash, so the
// memo keys use the operation-level execution hash rather than the package hash.
// Building it
// re-encodes the target's model controls and hashing it re-encoded the largest
// layer on every memo lookup, together 660 µs and 1.5 MB per call, so each
// pair's policy and its digest are computed once and shared as immutable values.
type gatewayDefaultLayer struct {
	policy protocol.ConversionPolicy
	digest [32]byte
}

var (
	gatewayDefaultLayerMu   sync.RWMutex
	gatewayDefaultLayerMemo = map[string]gatewayDefaultLayer{}
)

const gatewayDefaultLayerMemoCapacity = 256

func pairDefaultLayer(ingress, upstream *protocol.Compiled) (gatewayDefaultLayer, error) {
	key := ingress.ExecutionHash() + upstream.ExecutionHash()
	gatewayDefaultLayerMu.RLock()
	layer, cached := gatewayDefaultLayerMemo[key]
	gatewayDefaultLayerMu.RUnlock()
	if cached {
		return layer, nil
	}
	layer.policy = protocol.DefaultConversionPolicy(ingress, upstream)
	encoded, err := protocol.EncodeValue(layer.policy)
	if err != nil {
		return gatewayDefaultLayer{}, err
	}
	layer.digest = sha256.Sum256(encoded.Bytes())
	gatewayDefaultLayerMu.Lock()
	if len(gatewayDefaultLayerMemo) >= gatewayDefaultLayerMemoCapacity {
		gatewayDefaultLayerMemo = map[string]gatewayDefaultLayer{}
	}
	gatewayDefaultLayerMemo[key] = layer
	gatewayDefaultLayerMu.Unlock()
	return layer, nil
}

// resolveLayeredConversion shares one compiled conversion between equal layer
// lists: the pair's default policy followed by the layers a selection adds.
func resolveLayeredConversion(ingress, upstream *protocol.Compiled, def gatewayDefaultLayer, layers []protocol.ConversionPolicy) (*protocol.CompiledConversion, error) {
	hash := sha256.New()
	_, _ = hash.Write([]byte(ingress.ExecutionHash() + upstream.ExecutionHash()))
	_, _ = hash.Write(def.digest[:])
	for _, layer := range layers {
		encoded, err := protocol.EncodeValue(layer)
		if err != nil {
			return nil, err
		}
		_, _ = hash.Write(encoded.Bytes())
	}
	var key [32]byte
	hash.Sum(key[:0])
	gatewayConversionMemoMu.RLock()
	conversion, cached := gatewayConversionMemo[key]
	gatewayConversionMemoMu.RUnlock()
	if cached {
		return conversion.ForExecution(), nil
	}
	conversion, err := protocol.ResolveConversionForPair(ingress, upstream, append([]protocol.ConversionPolicy{def.policy}, layers...)...)
	if err != nil {
		return nil, err
	}
	gatewayConversionMemoMu.Lock()
	next := gatewayConversionMemo
	if len(next) >= gatewayConversionMemoCapacity {
		next = map[[32]byte]*protocol.CompiledConversion{}
	}
	next[key] = conversion
	gatewayConversionMemo = next
	gatewayConversionMemoMu.Unlock()
	return conversion.ForExecution(), nil
}

type conversionBindingScope struct {
	changed *storage.ProtocolBinding
	keys    map[storage.BindingKey]bool
	isolate bool
}

func (scope conversionBindingScope) includes(key storage.BindingKey) bool {
	if scope.changed != nil {
		return scope.changed.Key().Affects(key)
	}
	if scope.keys == nil {
		return true
	}
	for changed := range scope.keys {
		if changed.Affects(key) {
			return true
		}
	}
	return false
}

func (s *Server) prepareBindingUpdate(ctx context.Context, view conversionRegistry, policies []storage.ConversionPolicyRecord, bindings []storage.ProtocolBinding, changed storage.ProtocolBinding) ([]storage.ProtocolBinding, error) {
	next := slices.DeleteFunc(slices.Clone(bindings), func(binding storage.ProtocolBinding) bool { return binding.Key() == changed.Key() })
	next = append(next, changed)
	scope := conversionBindingScope{changed: &changed}
	verified, err := s.verifyConversionBindings(ctx, view, policies, next, scope)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(verified, func(binding storage.ProtocolBinding) bool { return !scope.includes(binding.Key()) }), nil
}

// prepareSourceBindingsUpdate replaces every kind="source" binding of sourceID and verifies
// all updated source contracts plus affected child model contracts in one pass.
func (s *Server) prepareSourceBindingsUpdate(ctx context.Context, view conversionRegistry, policies []storage.ConversionPolicyRecord, bindings []storage.ProtocolBinding, sourceID string, sourceBindings []storage.ProtocolBinding) ([]storage.ProtocolBinding, error) {
	next := slices.DeleteFunc(slices.Clone(bindings), func(binding storage.ProtocolBinding) bool {
		return binding.Kind == "source" && binding.SourceID == sourceID
	})
	keys := make(map[storage.BindingKey]bool, len(sourceBindings))
	for _, binding := range sourceBindings {
		keys[binding.Key()] = true
		next = append(next, binding)
	}
	scope := conversionBindingScope{keys: keys}
	verified, err := s.verifyConversionBindings(ctx, view, policies, next, scope)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(verified, func(binding storage.ProtocolBinding) bool { return !scope.includes(binding.Key()) }), nil
}

func (s *Server) verifyConversionBindings(ctx context.Context, view conversionRegistry, policies []storage.ConversionPolicyRecord, bindings []storage.ProtocolBinding, scopes ...conversionBindingScope) ([]storage.ProtocolBinding, error) {
	scope := conversionBindingScope{}
	if len(scopes) > 0 {
		scope = scopes[0]
	}
	updated := slices.Clone(bindings)
	models, err := s.store.ListModelsFiltered(ctx, storage.ModelListFilter{ShouldIncludeDisabledSources: true})
	if err != nil {
		return nil, err
	}
	sources, err := s.store.ListSources(ctx)
	if err != nil {
		return nil, err
	}
	sourceKeys := routing.IndexSources(sources)
	for i := range updated {
		b := &updated[i]
		if !scope.includes(b.Key()) {
			continue
		}
		if b.Unbound {
			continue
		}
		reject := func(err error) bool {
			if !scope.isolate {
				return false
			}
			b.Combinations = []protocol.CombinationReport{{CompilerVersion: protocol.CompilerVersion, Fidelity: "rejected", Issues: []protocol.ConversionIssue{{Code: protocol.VerificationRequired, Severity: protocol.SeverityError, Path: "/binding", Reason: err.Error()}}}}
			return true
		}
		upstream, ok := view.Pin(b.Binding.ProtocolID)
		if !ok {
			err := fmt.Errorf("inactive binding protocol %s", b.Binding.ProtocolID)
			if reject(err) {
				continue
			}
			return nil, err
		}
		issues := protocol.CheckBinding(b.Binding, upstream)
		if b.Kind == "group" {
			issues = protocol.CheckIngressBinding(b.Binding, upstream)
		}
		if err := protocol.IssuesError(issues); err != nil {
			if reject(err) {
				continue
			}
			return nil, err
		}
		if b.Kind == "group" {
			continue
		}
		checks, err := s.resolveBindingConversions(ctx, view, policies, bindings, *b, s.bindingModelReferences(*b, models, sourceKeys))
		if err != nil {
			if reject(err) {
				continue
			}
			return nil, err
		}
		b.Combinations = nil
		for _, check := range checks {
			b.Combinations = append(b.Combinations, protocol.VerifyBindingProfiles(ctx, check.ingress, upstream, b.Binding.Capabilities, check.conversion)...)
		}
		if !hasPassingGatewayCombination(b.Combinations) && !scope.isolate {
			return nil, fmt.Errorf("conversion policy leaves binding %s/%s without a verified route", b.SourceID, b.ModelID)
		}
	}
	return updated, nil
}

type conversionRegistry interface {
	IDs() []string
	Pin(string) (*protocol.Compiled, bool)
}
type conversionDefinitions map[string]*protocol.Compiled

func (d conversionDefinitions) IDs() []string {
	ids := []string{}
	for id := range d {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
func (d conversionDefinitions) Pin(id string) (*protocol.Compiled, bool) {
	v, ok := d[id]
	return v, ok
}

func (s *Server) bindingModelReferences(binding storage.ProtocolBinding, models []storage.Model, sourceKeys routing.Sources) []config.ModelRef {
	references := []config.ModelRef{}
	for _, model := range models {
		if model.SourceID == binding.SourceID && (binding.Kind == "source" || model.ID == binding.ModelID) {
			if ref, ok := sourceKeys.Resolve(model); ok {
				references = append(references, ref)
			}
		}
	}
	if len(references) == 0 {
		references = append(references, config.ModelRef{ID: binding.ModelID, SourceID: binding.SourceID, Name: binding.ModelID})
	}
	return references
}

// --- conversion_policy_admin.go ---

func (s *Server) registerConversionPolicyRoutes(group *route.RouterGroup) {
	p := group.Group("/conversion-policies")
	p.GET("", s.adminConversionPolicies)
	p.PUT("/:policyId/draft", s.adminConversionDraft)
	p.GET("/:policyId/revisions", s.adminConversionRevisions)
	p.POST("/:policyId/verify", s.adminConversionVerify)
	p.POST("/:policyId/probe-signature", s.adminConversionSignatureProbe)
	p.POST("/:policyId/activate", s.adminConversionActivate)
	p.POST("/preview", s.adminConversionPreview)
	group.GET("/continuations", func(ctx context.Context, c *app.RequestContext) {
		stats, err := s.store.ContinuationStats(ctx)
		if err != nil {
			respondProtocolError(ctx, c, err)
			return
		}
		respondOK(ctx, c, stats)
	})
	group.DELETE("/continuations", func(ctx context.Context, c *app.RequestContext) {
		if err := s.store.ClearContinuations(ctx, c.Query("session")); err != nil {
			respondProtocolError(ctx, c, err)
			return
		}
		respondOK(ctx, c, utils.H{"deleted": true})
	})
}

func (s *Server) adminConversionPolicies(ctx context.Context, c *app.RequestContext) {
	items, err := s.store.ListConversionPolicies(ctx, false)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"items": items})
}
func (s *Server) adminConversionDraft(ctx context.Context, c *app.RequestContext) {
	var input struct {
		Policy       protocol.ConversionPolicy `json:"policy"`
		ExpectedHash string                    `json:"expectedHash"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	if input.Policy.ID != c.Param("policyId") {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_conversion_policy", "policy id differs from route")
		return
	}
	record, err := s.store.SaveConversionDraft(ctx, input.Policy, input.ExpectedHash)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, record)
}
func (s *Server) adminConversionRevisions(ctx context.Context, c *app.RequestContext) {
	items, err := s.store.ConversionRevisions(ctx, c.Param("policyId"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"items": items})
}

func (s *Server) adminConversionVerify(ctx context.Context, c *app.RequestContext) {
	var input struct {
		Hash string `json:"hash"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	drafts, err := s.store.ListConversionPolicies(ctx, false)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	for _, record := range drafts {
		if record.ID != c.Param("policyId") {
			continue
		}
		if input.Hash != record.Hash {
			respondProtocolError(ctx, c, protocol.ErrRevisionConflict)
			return
		}
		if _, err := protocol.ResolveConversion(record.Policy); err != nil {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_conversion_policy", err.Error())
			return
		}
		view := service.View()
		for _, source := range view.IDs() {
			ingress, _ := view.Pin(source)
			if !ingress.Supports(protocol.DecodeRequest) {
				continue
			}
			for _, target := range view.IDs() {
				upstream, _ := view.Pin(target)
				if !upstream.Supports(protocol.EncodeRequest) {
					continue
				}
				policy, e := protocol.ResolveConversionForPair(ingress, upstream, protocol.DefaultConversionPolicy(ingress, upstream), record.Policy)
				if e != nil {
					respondFail(ctx, c, http.StatusBadRequest, "invalid_conversion_policy", e.Error())
					return
				}
				record.Reports = append(record.Reports, protocol.VerifyBindingProfiles(ctx, ingress, upstream, upstream.DeclaredCapabilities(), policy)...)
			}
		}
		record.CompilerVersion = protocol.CompilerVersion
		if err := s.store.SaveConversionRevision(ctx, record); err != nil {
			respondProtocolError(ctx, c, err)
			return
		}
		respondOK(ctx, c, record)
		return
	}
	respondFail(ctx, c, http.StatusNotFound, "not_found", "conversion draft not found")
}

func (s *Server) adminConversionActivate(ctx context.Context, c *app.RequestContext) {
	var input struct {
		Hash           string                   `json:"hash"`
		ExpectedActive string                   `json:"expectedActive"`
		Selector       protocol.ConversionMatch `json:"selector"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	// Selectors choose a protocol pair. Per-model rules belong to the rule's
	// context condition or explicit model binding override.
	if input.Selector.Model != "" || input.Selector.Operation != "" || input.Selector.Transport != "" || input.Selector.NodeKind != "" || input.Selector.Path != "" || input.Selector.Present != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_conversion_policy", "policy selector only accepts protocol identity fields")
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	revisions, err := s.store.ConversionRevisions(ctx, c.Param("policyId"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	var selected *storage.ConversionPolicyRecord
	for i := range revisions {
		if revisions[i].Hash == input.Hash {
			selected = &revisions[i]
			break
		}
	}
	if selected == nil {
		respondFail(ctx, c, http.StatusNotFound, "not_found", "verified policy revision not found")
		return
	}
	if _, err := protocol.ResolveConversion(selected.Policy); err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_conversion_policy", err.Error())
		return
	}
	if selected.CompilerVersion != protocol.CompilerVersion {
		respondFail(ctx, c, http.StatusBadRequest, "verification_required", "policy verification is stale")
		return
	}
	selected.Selector = input.Selector
	selected.ActiveHash = selected.Hash
	policies, before, generation, err := s.store.ConversionSnapshot(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	next := []storage.ConversionPolicyRecord{}
	for _, p := range policies {
		if p.ID == selected.ID {
			if p.Hash == selected.Hash {
				continue
			}
			// Activation changes the default selection, not the immutable revision
			// directory used by bindings pinned to an older revision.
			p.ActiveHash = ""
		}
		next = append(next, p)
	}
	next = append(next, *selected)
	view := service.View()
	// Check every active pair, even if it currently has no bound model.
	for _, source := range view.IDs() {
		a, _ := view.Pin(source)
		for _, target := range view.IDs() {
			b, _ := view.Pin(target)
			if _, err := resolveGatewayConversion(next, nil, a, b, config.ModelRef{}, "", protocol.HTTPJSON); err != nil {
				respondFail(ctx, c, http.StatusBadRequest, "invalid_conversion_policy", err.Error())
				return
			}
		}
	}
	after, err := s.verifyConversionBindings(ctx, view, next, before)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	if err := s.store.ActivateConversion(ctx, selected.ID, selected.Hash, input.ExpectedActive, input.Selector, before, after, generation); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	s.invalidateRouteCache()
	respondOK(ctx, c, utils.H{"activeHash": selected.Hash, "bindings": len(after)})
}

func (s *Server) adminConversionPreview(ctx context.Context, c *app.RequestContext) {
	var budgetOK bool
	ctx, budgetOK = s.pinProtocolRequest(ctx, c)
	if !budgetOK {
		return
	}
	var input struct {
		Policy    protocol.ConversionPolicy  `json:"policy"`
		Phase     protocol.ConversionPhase   `json:"phase"`
		Sequence  bool                       `json:"sequence"`
		Direction protocol.Direction         `json:"direction,omitempty"`
		Context   protocol.ConversionContext `json:"context"`
		Input     protocol.Value             `json:"input"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	if input.Phase == protocol.ConversionWire || input.Phase == protocol.ConversionSourceEvent {
		preview := service.PreviewWorkflow(ctx, protocol.PreviewInput{Mode: "conversion", ConversionPolicy: &input.Policy, ConversionPhase: input.Phase, Direction: input.Direction, ConversionContext: input.Context, Input: input.Input, Sequence: input.Sequence})
		if err := protocol.IssuesError(preview.Issues); err != nil {
			respondProtocolError(ctx, c, err)
			return
		}
		respondOK(ctx, c, utils.H{"output": preview.Output, "issues": preview.Issues, "effective": preview.Effective, "persistentWrites": false})
		return
	}
	policy, route, err := service.ResolvePreviewConversion(input.Context, input.Phase, &input.Policy)
	if err == nil {
		var operation protocol.EvaluationContext
		operation, err = operation.WithOperation(c.GetString("requestID"), time.Now().Unix())
		route = route.WithOperation(operation)
	}
	route.ResponseWire = input.Direction == protocol.EncodeResponse || input.Direction == protocol.EncodeEvent
	input.Context = route
	if err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_conversion_policy", err.Error())
		return
	}
	sink := &protocol.DiagnosticSink{}
	var output any
	switch input.Phase {
	case protocol.ConversionIngress:
		output, err = policy.ProjectSemanticValue(ctx, input.Phase, input.Input, input.Context, sink)
	case protocol.ConversionRequest:
		var request protocol.Request
		if err = input.Input.Decode(&request); err == nil {
			output, err = policy.Request(ctx, &request, input.Context, sink)
		}
	case protocol.ConversionResponse:
		var response protocol.Response
		if err = input.Input.Decode(&response); err == nil {
			output, err = policy.Response(ctx, &response, input.Context, sink)
		}
	case protocol.ConversionEvent:
		var event protocol.Event
		if err = input.Input.Decode(&event); err == nil {
			route, err = policy.WithFrameUsage(input.Context, []protocol.Event{event})
			if err == nil {
				output, err = policy.Event(ctx, event, route, sink)
			}
		}
	default:
		err = protocolManagementInputError(protocol.ErrDirectPhaseEvaluationUnsupported)
	}
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"output": output, "issues": sink.Issues(), "effective": policy, "persistentWrites": false})
}

// --- conversion_probe.go ---

func (s *Server) providerEvidenceScope(ref config.ModelRef) (string, error) {
	codec, err := protocol.NewContinuationCodec(s.config.GetDBEncryptionKey())
	if err != nil {
		return "", err
	}
	scope, _ := protocol.EncodeValue(modelProtocolScope(ref))
	return codec.Digest(string(scope.Bytes())), nil
}

func (s *Server) loadProviderConversionEvidence(ctx context.Context, c *protocol.CompiledConversion, model config.ModelRef, upstream *protocol.Compiled) error {
	needed := false
	for _, r := range c.Policy.Rules {
		needed = needed || r.Enabled && r.Action == "provider_signature"
	}
	if !needed {
		return nil
	}
	scope, err := s.providerEvidenceScope(model)
	if err != nil {
		return err
	}
	c.VerifiedProviderRules, err = s.store.ConversionProviderEvidence(ctx, c.Hash, scope, upstream.Hash(), time.Now().Unix())
	return err
}

// Explicit admin action: performs a synthetic request, never executes any tool
// the provider returns. Evidence authorizes one exact policy/account/model only.
func (s *Server) adminConversionSignatureProbe(ctx context.Context, c *app.RequestContext) {
	var input struct {
		Hash      string `json:"hash"`
		RuleID    string `json:"ruleId"`
		IngressID string `json:"ingressId"`
		SourceID  string `json:"sourceId"`
		ModelID   string `json:"modelId"`
		KeyIndex  *int   `json:"keyIndex,omitempty"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	fail := func(err error) {
		respondFail(ctx, c, http.StatusBadRequest, "conversion_verification_failed", err.Error())
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	view := service.View()
	ingress, ok := view.Pin(input.IngressID)
	if !ok {
		fail(fmt.Errorf("select an active ingress protocol"))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	models, err := s.store.ListModelsFiltered(ctx, storage.ModelListFilter{ShouldIncludeDisabledSources: true})
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	sources, err := s.store.ListSources(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	sourceKeys := routing.IndexSources(sources)
	var model config.ModelRef
	for _, m := range models {
		if m.ID == input.ModelID && m.SourceID == input.SourceID {
			model, _ = sourceKeys.Resolve(m)
			break
		}
	}
	if model.ID == "" || !model.ToolsCapable {
		fail(fmt.Errorf("model requires an explicitly enabled function-tool capability"))
		return
	}
	if input.KeyIndex != nil {
		selected := false
		for _, source := range sources {
			if source.ID != input.SourceID {
				continue
			}
			index := *input.KeyIndex
			if index < 0 || index >= len(source.APIKeys) {
				break
			}
			key := source.APIKeys[index]
			for _, allowed := range source.EffectiveKeys() {
				if !key.Disabled && allowed.Value == key.Value && allowed.KeyAllowsModel(model.ID) {
					model.APIKey, selected = key.Value, true
					break
				}
			}
		}
		if !selected {
			fail(fmt.Errorf("keyIndex must select an enabled source key permitted to call this model"))
			return
		}
	}
	policies, bindings, _, err := s.store.ConversionSnapshot(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	candidate, e := makeGatewayCandidate(view, bindings, model, protocol.HTTPJSON, "generate")
	if e != nil {
		fail(e)
		return
	}
	defer s.protocolUses.acquire(candidate.binding.ProtocolID, candidate.compiled.Hash())()
	drafts, err := s.store.ListConversionPolicies(ctx, false)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	var draft *storage.ConversionPolicyRecord
	for i := range drafts {
		if drafts[i].ID == c.Param("policyId") && drafts[i].Hash == input.Hash {
			draft = &drafts[i]
			break
		}
	}
	if draft == nil {
		respondProtocolError(ctx, c, protocol.ErrRevisionConflict)
		return
	}
	next := []storage.ConversionPolicyRecord{}
	for _, p := range policies {
		if p.ID != draft.ID {
			next = append(next, p)
		}
	}
	selected := *draft
	selected.ActiveHash = selected.Hash
	selected.Selector = protocol.ConversionMatch{SourceID: input.IngressID, TargetID: candidate.compiled.Identity().DefinitionID}
	next = append(next, selected)
	conversion, err := resolveGatewayConversion(next, bindings, ingress, candidate.compiled, model, candidate.operationName, candidate.operation.Transport)
	if err != nil {
		fail(err)
		return
	}
	var signature protocol.Value
	route := candidate.conversionContext(ingress, false)
	for _, r := range conversion.Policy.Rules {
		if r.ID == input.RuleID && r.Enabled && r.Action == "provider_signature" && r.Match.MatchesContext(route) {
			signature, err = protocol.ProviderSignatureValue(r.Value)
			break
		}
	}
	if err != nil || signature.IsZero() {
		fail(fmt.Errorf("select an enabled provider_signature rule matching this protocol and model"))
		return
	}
	if err = s.validateOutbound(model.BaseURL); err != nil {
		fail(err)
		return
	}
	origin := protocol.Provenance{Protocol: candidate.compiled.Identity(), Direction: protocol.DecodeResponse, Scope: candidate.scope}
	local := protocol.Provenance{Protocol: protocol.AgentIdentity()}
	schema, _ := protocol.ParseValue([]byte(`{"type":"object","properties":{},"additionalProperties":false}`))
	args, _ := protocol.ParseValue([]byte(`{}`))
	result, _ := protocol.ParseValue([]byte(`{"result":"ok"}`))
	name, id := protocol.StringValue("elysia_signature_probe"), protocol.StringValue("elysia_probe_1")
	request, err := candidate.compiled.BuildAgentRequest(ctx, protocol.Request{SchemaVersion: protocol.ProtocolCoreVersion, Source: protocol.AgentIdentity(), Model: protocol.StringValue(model.Identifier()), Content: []protocol.Node{
		{Kind: protocol.MessageNode, Role: protocol.StringValue("user"), Children: []protocol.Node{{Kind: protocol.TextNode, Payload: protocol.StringValue("This is a compatibility probe. After the tool result, reply OK. Do not call any tools.")}}},
		{Kind: protocol.ToolCallNode, CallID: id, Name: name, Input: &protocol.ToolInput{Kind: protocol.JSONInput, Value: args}, Source: &origin, Resources: []protocol.Resource{{Kind: "signature", ID: signature, Scope: candidate.scope}}},
		{Kind: protocol.ToolResultNode, CallID: id, Name: name, Payload: result, Source: &local},
	}, Tools: []protocol.Tool{{Kind: protocol.FunctionTool, Name: name, InputSchema: schema}}}, protocol.AgentPreferences{MaxOutputTokens: 32})
	if err != nil {
		fail(err)
		return
	}
	// Signature acceptance does not request a change to the model's thinking mode.
	request.Reasoning = nil
	options, err := (protocol.EvaluationContext{Scope: candidate.scope, InterleavedThinking: candidate.operation.IsInterleavedThinking}).WithOperation(c.GetString("requestID"), time.Now().Unix())
	if err != nil {
		fail(err)
		return
	}
	request, err = conversion.Request(ctx, request, route.WithOperation(options), nil)
	if err != nil {
		fail(err)
		return
	}
	if err = protocol.IssuesError(protocol.CheckRoute(request, candidate.compiled, candidate.binding, candidate.scope, protocol.HTTPJSON)); err != nil {
		fail(err)
		return
	}
	options = options.WithDocumentInstructions()
	options.ClientOutput = request.ClientOutput
	options.State = protocol.NewEvaluationState()
	defer options.State.Release()
	wire, err := candidate.compiled.EncodeRequestValue(ctx, request, options)
	if err != nil {
		fail(err)
		return
	}
	if err = candidate.compiled.CheckOperationValueInput(ctx, candidate.operationName, wire); err != nil {
		fail(err)
		return
	}
	response, err := s.protocolTransport.SendProtocolRequest(ctx, model.BaseURL, model.APIKey, candidate.operation, wire.Bytes(), map[string]string{"model": model.Identifier()})
	if err != nil {
		fail(err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		fail(fmt.Errorf("upstream rejected compatibility probe with HTTP %d", response.StatusCode))
		return
	}
	body, err := protocol.ReadBoundedBody(response.Body, candidate.compiled.ResourceLimits().BufferBytes)
	if err != nil {
		fail(err)
		return
	}
	semantic, err := candidate.compiled.DecodeResponse(ctx, body, options)
	if err == nil {
		err = protocol.CheckGenerationOutcome(semantic)
	}
	if err == nil {
		err = protocol.IssuesError(protocol.CheckModelResponse(semantic, candidate.compiled, candidate.binding, candidate.scope))
	}
	if err != nil {
		fail(err)
		return
	}
	scope, err := s.providerEvidenceScope(model)
	if err != nil {
		fail(err)
		return
	}
	expires := time.Now().Add(30 * 24 * time.Hour).Unix()
	if err = s.store.SaveConversionProviderEvidence(ctx, conversion.Hash, input.RuleID, scope, candidate.compiled.Hash(), expires); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"verified": true, "policyHash": conversion.Hash, "ruleId": input.RuleID, "targetRevision": candidate.compiled.Hash(), "modelId": model.Identifier(), "expiresAt": expires, "toolsExecuted": false})
}

// --- custom_protocol_admin.go ---

const protocolAdminMaxBodyBytes = 8 << 20

func findCustomProtocolTestModel(ctx context.Context, store *storage.Store, sourceID, modelName string) (storage.Model, bool) {
	models, err := store.ListModelsFiltered(ctx, storage.ModelListFilter{SourceID: strings.TrimSpace(sourceID)})
	if err != nil {
		return storage.Model{}, false
	}
	modelName = strings.TrimSpace(modelName)
	for _, model := range models {
		if model.Name == modelName || model.ID == modelName {
			return model, true
		}
	}
	for _, model := range models {
		if strings.EqualFold(model.Name, modelName) || strings.EqualFold(model.ID, modelName) {
			return model, true
		}
	}
	return storage.Model{}, false
}

func bindAdminJSON(c *app.RequestContext, target any) error {
	body, err := io.ReadAll(io.LimitReader(requestBody(c), protocolAdminMaxBodyBytes))
	if err != nil {
		return err
	}
	return sonic.ConfigStd.Unmarshal(body, target)
}

// probeTimeout 计算探活类请求(真实测试/试拉/助手)的超时:自定义基础值,
// 被更短的 HTTP 全局超时钳制。
func (s *Server) probeTimeout(base time.Duration) time.Duration {
	if seconds := s.config.GetHTTPTimeout(); seconds > 0 && time.Duration(seconds)*time.Second < base {
		return time.Duration(seconds) * time.Second
	}
	return base
}

func truncateForDisplay(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	// 按字节截断可能劈开多字节字符：回退到最近的 rune 边界再切。
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + fmt.Sprintf("\n…（已截断，共 %d 字节）", len(value))
}
