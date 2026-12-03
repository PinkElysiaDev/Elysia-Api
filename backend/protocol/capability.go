package protocol

import (
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/elysia-api/backend/protocol/diagnostic"
)

// --- capability.go ---

type (
	Capability    = diagnostic.Capability
	CapabilitySet = diagnostic.CapabilitySet
)

const (
	TextCapability                      = diagnostic.TextCapability
	OutputConstraintsCapability         = diagnostic.OutputConstraintsCapability
	FunctionToolsCapability             = diagnostic.FunctionToolsCapability
	FreeTextToolsCapability             = diagnostic.FreeTextToolsCapability
	ServerToolsCapability               = diagnostic.ServerToolsCapability
	NativeExtensionsCapability          = diagnostic.NativeExtensionsCapability
	ControlStateCapability              = diagnostic.ControlStateCapability
	ImagesCapability                    = diagnostic.ImagesCapability
	AudioCapability                     = diagnostic.AudioCapability
	VideoCapability                     = diagnostic.VideoCapability
	DocumentsCapability                 = diagnostic.DocumentsCapability
	ReasoningCapability                 = diagnostic.ReasoningCapability
	ReasoningHistoryRetentionCapability = diagnostic.ReasoningHistoryRetentionCapability
	SignaturesCapability                = diagnostic.SignaturesCapability
	EncryptedReasoningCapability        = diagnostic.EncryptedReasoningCapability
	CacheBreakpointsCapability          = diagnostic.CacheBreakpointsCapability
	CacheKeysCapability                 = diagnostic.CacheKeysCapability
	CacheRetentionCapability            = diagnostic.CacheRetentionCapability
	CacheResourcesCapability            = diagnostic.CacheResourcesCapability
	CacheOptionsCapability              = diagnostic.CacheOptionsCapability
	CachePrewarmCapability              = diagnostic.CachePrewarmCapability
	SessionsCapability                  = diagnostic.SessionsCapability
	RealtimeMediaCapability             = diagnostic.RealtimeMediaCapability
	AsyncJobsCapability                 = diagnostic.AsyncJobsCapability
	UsageCapability                     = diagnostic.UsageCapability
)

// CheckToolAssociations checks only the history relation. It is also used on
// decoded final wire output, where account provenance is held by the caller.
func CheckToolAssociations(nodes []Node, limits Limits) []ConversionIssue {
	check := capabilityCheck{limits: limits}
	var visit func([]Node, string, int)
	visit = func(items []Node, path string, depth int) {
		if depth > limits.Depth {
			check.add(LimitExceeded, path, "", "tool history depth exceeded")
			return
		}
		for i, n := range items {
			check.nodes++
			if check.nodes > limits.Nodes {
				check.add(LimitExceeded, path, "", "tool history node limit exceeded")
				return
			}
			at := fmt.Sprintf("%s/%d", path, i)
			if n.Kind == ServerToolNode {
				continue // Upstream execution cannot authorize a client result.
			}
			if n.Kind == ToolCallNode {
				check.call(n, at)
			}
			if n.Kind == ToolResultNode {
				check.result(n, at)
			}
			visit(n.Children, at+"/children", depth+1)
			visit(n.ReasoningContent, at+"/reasoningContent", depth+1)
		}
	}
	visit(nodes, "/content", 1)
	var issues []ConversionIssue
	for _, issue := range check.issues {
		if issue.Code == InvalidInput || issue.Code == InvalidAssociation || issue.Code == LimitExceeded {
			issues = append(issues, issue)
		}
	}
	return issues
}

type capabilityCheck struct {
	target  Target
	limits  Limits
	nodes   int
	issues  []ConversionIssue
	calls   map[string]struct{}
	results map[string]struct{}
}

// CheckRequest inspects actual content before routing. Unsupported data is
// diagnosed; it is never removed to fit the selected target's declarations.
func CheckRequest(request *Request, target Target, limits Limits) []ConversionIssue {
	if requestCheckUnchanged(request, target, limits) {
		return nil
	}
	var content []Node
	if request != nil {
		content = request.Content
	}
	return checkRequestContent(request, slices.Values(content), target, limits)
}

func checkRequestContent(request *Request, content iter.Seq[Node], target Target, limits Limits) []ConversionIssue {
	check := capabilityCheck{target: target, limits: limits}
	if err := limits.Validate(); err != nil {
		check.add(InvalidDefinition, "", "", err.Error())
		return check.issues
	}
	if request == nil || request.SchemaVersion != ProtocolCoreVersion {
		check.add(InvalidInput, "/schemaVersion", "", "missing request or unsupported semantic contract version")
		return check.issues
	}
	if !request.Parameters["outputConstraint"].IsZero() {
		check.require(OutputConstraintsCapability, outputConstraintPath)
	}
	if request.Reasoning != nil && !request.Reasoning.HistoryRetention.IsZero() {
		const path = "/reasoning/historyRetention"
		if !request.Reasoning.HistoryRetention.IsString("all") {
			check.add(InvalidInput, path, ReasoningHistoryRetentionCapability, "history retention must be all when present")
		} else {
			check.require(ReasoningHistoryRetentionCapability, path)
		}
	}
	var pathBuffer [256]byte
	root := diagnosticPath(pathBuffer[:0])
	for index, tool := range request.Tools {
		path := root.suffix("/tools").index(index)
		switch tool.Kind {
		case FunctionTool:
			check.requirePath(FunctionToolsCapability, path)
			check.requireNamePath(tool.Name, path.suffix("/name"))
		case FreeTextTool:
			check.requirePath(FreeTextToolsCapability, path)
			check.requireNamePath(tool.Name, path.suffix("/name"))
		case ServerTool:
			check.requirePath(ServerToolsCapability, path)
			check.nativePath(tool.Native, path)
		case OpaqueTool:
			check.requirePath(NativeExtensionsCapability, path)
			check.nativePath(tool.Native, path)
		default:
			check.addPath(InvalidInput, path.suffix("/kind"), "", "unknown tool kind")
		}
		check.cachePath(tool.Cache, path.suffix("/cache"))
	}
	check.contentIterator(content, root.suffix("/content"), 1, false)
	check.cachePath(request.Cache, root.suffix("/cache"))
	check.resourcesPath(request.Resources, root.suffix("/resources"))
	return check.issues
}

func (check *capabilityCheck) add(code IssueCode, path string, capability Capability, reason string) {
	check.issues = append(check.issues, ConversionIssue{Code: code, Severity: SeverityError, Protocol: check.target.Protocol,
		Direction: check.target.Direction, Stage: "check", Path: path, Capability: capability, Reason: reason,
		Suggestion: "Select a compatible target or correct the protocol definition and verify it again."})
}

func (check *capabilityCheck) require(capability Capability, path string) {
	if !check.target.Capabilities[capability] {
		check.add(UnsupportedCapability, path, capability, "target does not declare this capability")
	}
}

func (check *capabilityCheck) requireName(value Value, path string) {
	var name string
	if err := value.Decode(&name); err != nil || name == "" || value.IsNull() {
		check.add(InvalidInput, path, "", "a nonempty string is required")
	}
}

func (check *capabilityCheck) native(native *Native, path string) {
	if native == nil || !CanPreserveNative(native.Source, check.target) {
		check.add(UnsupportedNative, path, NativeExtensionsCapability, "opaque content lacks compatible native provenance")
		return
	}
	if !CheckScope(native.Source.Scope, check.target.Scope) {
		check.add(ResourceScopeMismatch, path, "", "native scope differs from target")
	}
}

func (check *capabilityCheck) contentPath(nodes []Node, path diagnosticPath, depth int, isServerArtifact bool) {
	check.contentIterator(slices.Values(nodes), path, depth, isServerArtifact)
}

func (check *capabilityCheck) contentIterator(nodes iter.Seq[Node], path diagnosticPath, depth int, isServerArtifact bool) {
	if depth > check.limits.Depth {
		check.addPath(LimitExceeded, path, "", "content nesting exceeds configured limit")
		return
	}
	index := 0
	for node := range nodes {
		check.nodes++
		if check.nodes > check.limits.Nodes {
			check.addPath(LimitExceeded, path, "", "content node count exceeds configured limit")
			return
		}
		location := path.index(index)
		index++
		if isServerArtifact && (node.Kind == ToolCallNode || node.Kind == ToolResultNode || node.Kind == ServerToolNode) {
			check.addPath(InvalidInput, location.suffix("/kind"), ServerToolsCapability, "server artifacts cannot contain tool executions or client calls and results")
			continue
		}
		check.metadataSnapshotPath(node.Metadata, location.suffix("/metadata"))
		switch node.Kind {
		case MessageNode:
			check.requireNamePath(node.Role, location.suffix("/role"))
		case TextNode, RefusalNode:
			check.requirePath(TextCapability, location)
		case ImageNode:
			check.requirePath(ImagesCapability, location)
		case AudioNode:
			check.requirePath(AudioCapability, location)
		case VideoNode:
			check.requirePath(VideoCapability, location)
		case DocumentNode:
			check.requirePath(DocumentsCapability, location)
		case ReasoningNode:
			check.requirePath(ReasoningCapability, location)
			if node.ReasoningForm != "" && node.ReasoningForm != SummaryReasoning && node.ReasoningForm != StructuredReasoning {
				check.addPath(InvalidInput, location.suffix("/reasoningForm"), ReasoningCapability, "unknown reasoning representation")
			}
			if node.ReasoningForm != "" && !node.Payload.IsZero() {
				check.addPath(InvalidInput, location.suffix("/payload"), ReasoningCapability, "reasoning summary text belongs to ordered children")
			}
			if node.ReasoningForm == SummaryReasoning || node.ReasoningForm == StructuredReasoning {
				for i, child := range node.Children {
					if child.Kind != TextNode {
						check.addPath(InvalidInput, location.suffix("/children").index(i).suffix("/kind"), ReasoningCapability, "reasoning summary parts must be text")
					}
				}
			}
		case ToolCallNode:
			check.callPath(node, location)
		case ToolResultNode:
			check.resultPath(node, location)
		case ServerToolNode:
			check.serverToolPath(node, location)
		case OpaqueNode:
			check.requirePath(NativeExtensionsCapability, location)
			check.nativePath(node.Native, location)
		default:
			check.addPath(InvalidInput, location.suffix("/kind"), "", "unknown semantic content kind")
		}
		check.cachePath(node.Cache, location.suffix("/cache"))
		check.resourcesPath(node.Resources, location.suffix("/resources"))
		if node.ReasoningContent != nil {
			if node.Kind != ReasoningNode || node.ReasoningForm != StructuredReasoning {
				check.addPath(InvalidInput, location.suffix("/reasoningContent"), ReasoningCapability, "reasoning content requires structured reasoning")
			}
			for i, part := range node.ReasoningContent {
				var text string
				if part.Kind != TextNode || part.Payload.IsZero() || part.Payload.IsNull() || part.Payload.Decode(&text) != nil {
					check.addPath(InvalidInput, location.suffix("/reasoningContent").index(i), ReasoningCapability, "visible reasoning parts must contain string text")
				}
			}
			check.contentPath(node.ReasoningContent, location.suffix("/reasoningContent"), depth+1, isServerArtifact)
		}
		if len(node.Children) > 0 {
			check.contentPath(node.Children, location.suffix("/children"), depth+1, isServerArtifact || node.Kind == ServerToolNode)
		}
	}
}

func (check *capabilityCheck) callPath(node Node, path diagnosticPath) {
	check.requireNamePath(node.Name, path.suffix("/name"))
	check.requireNamePath(node.CallID, path.suffix("/callId"))
	var id string
	if err := node.CallID.Decode(&id); err == nil && id != "" {
		if _, hasCall := check.calls[id]; hasCall {
			check.addPath(InvalidAssociation, path.suffix("/callId"), "", "call identity was already used")
		}
		if check.calls == nil {
			check.calls = make(map[string]struct{}, 4)
		}
		check.calls[id] = struct{}{}
	}
	if node.Input == nil || node.Input.Value.IsZero() {
		check.addPath(InvalidInput, path.suffix("/input"), "", "tool input is missing")
		return
	}
	switch node.Input.Kind {
	case JSONInput:
		check.requirePath(FunctionToolsCapability, path)
	case TextInput:
		check.requirePath(FreeTextToolsCapability, path)
		var text string
		if err := node.Input.Value.Decode(&text); err != nil || node.Input.Value.IsNull() {
			check.addPath(InvalidInput, path.suffix("/input/value"), "", "free text input must be a string")
		}
	default:
		check.addPath(InvalidInput, path.suffix("/input/kind"), "", "unknown tool input kind")
	}
}

func (check *capabilityCheck) resultPath(node Node, path diagnosticPath) {
	check.requireNamePath(node.CallID, path.suffix("/callId"))
	var id string
	if err := node.CallID.Decode(&id); err != nil || id == "" {
		return
	}
	if _, hasCall := check.calls[id]; !hasCall {
		check.addPath(InvalidAssociation, path.suffix("/callId"), "", "result has no preceding call in this history")
	}
	if _, hasResult := check.results[id]; hasResult {
		check.addPath(InvalidAssociation, path.suffix("/callId"), "", "call already has a result")
	}
	if check.results == nil {
		check.results = make(map[string]struct{}, 4)
	}
	check.results[id] = struct{}{}
	if node.Payload.IsZero() && len(node.Children) == 0 {
		check.addPath(InvalidInput, path.suffix("/payload"), "", "tool result payload is missing")
	}
}

func (check *capabilityCheck) cachePath(intents []CacheIntent, path diagnosticPath) {
	for index, intent := range intents {
		location := path.index(index)
		switch intent.Kind {
		case "breakpoint":
			check.requirePath(CacheBreakpointsCapability, location)
			if intent.Value.IsNull() {
				if !intent.TTL.IsZero() {
					check.addPath(InvalidInput, location.suffix("/ttl"), CacheBreakpointsCapability, "a null policy cannot contain TTL")
				}
			} else if policy, err := intent.Value.ReadObject(); err != nil {
				check.addPath(InvalidInput, location.suffix("/value"), CacheBreakpointsCapability, "cache policy must be an object or null")
			} else if !policy["ttl"].IsZero() {
				check.addPath(InvalidInput, location.suffix("/value/ttl"), CacheBreakpointsCapability, "move ttl to the cache intent's ttl field")
			}
		case "key":
			check.requirePath(CacheKeysCapability, location)
		case "retention":
			check.requirePath(CacheRetentionCapability, location)
		case "resource":
			check.requirePath(CacheResourcesCapability, location)
			if intent.Resource == nil {
				check.addPath(InvalidInput, location, CacheResourcesCapability, "cache reference is missing")
			} else {
				check.resourcesPath([]Resource{*intent.Resource}, location.suffix("/resource"))
			}
		case "mode":
			check.requirePath(CacheOptionsCapability, location)
			var mode string
			if err := intent.Value.Decode(&mode); err != nil || (mode != "explicit" && mode != "implicit") {
				check.addPath(InvalidInput, location.suffix("/value"), CacheOptionsCapability, "cache mode must be explicit or implicit")
			}
		case "options.ttl":
			check.requirePath(CacheOptionsCapability, location)
			var ttl string
			if err := intent.Value.Decode(&ttl); err != nil || ttl == "" {
				check.addPath(InvalidInput, location.suffix("/value"), CacheOptionsCapability, "minimum cache lifetime must be a nonempty string")
			}
		case "prewarm":
			check.requirePath(CachePrewarmCapability, location)
		default:
			check.addPath(InvalidInput, location.suffix("/kind"), "", "unknown cache intent")
		}
	}
}

func (check *capabilityCheck) resourcesPath(resources []Resource, path diagnosticPath) {
	for index, resource := range resources {
		location := path.index(index)
		if resource.ID.IsZero() || resource.ID.IsNull() || resource.Scope.Provider == "" || resource.Scope.Account == "" {
			check.addPath(InvalidInput, location, "", "resource requires an identity and provider/account provenance")
		}
		if !CheckScope(resource.Scope, check.target.Scope) {
			check.addPath(ResourceScopeMismatch, location, "", "resource provider/account/model/session differs from target")
		}
		switch resource.Kind {
		case "signature":
			check.requirePath(SignaturesCapability, location)
		case "encrypted_content":
			check.requirePath(EncryptedReasoningCapability, location)
		case "session":
			check.requirePath(SessionsCapability, location)
		case "file", "file_id":
			check.requirePath(DocumentsCapability, location)
		case "audio", "container":
			if resource.Kind == "audio" {
				check.requirePath(AudioCapability, location)
			} else {
				check.requirePath(ServerToolsCapability, location)
			}
		case "cache":
			check.requirePath(CacheResourcesCapability, location)
		default:
			check.addPath(UnsupportedNative, location, NativeExtensionsCapability, "resource kind has no declared mapping")
		}
	}
}

func (check *capabilityCheck) metadataSnapshot(metadata []ResponseMetadata, path string) {
	for index, field := range metadata {
		check.metadataValue(field, fmt.Sprintf("%s/%d", path, index))
		if field.Update != "" {
			check.add(InvalidInput, fmt.Sprintf("%s/%d/update", path, index), "", "metadata snapshots cannot carry update instructions")
		}
	}
}

func (check *capabilityCheck) metadataValue(field ResponseMetadata, path string) {
	if err := validateCoreMetadataValue(field, path); err != nil {
		for _, issue := range err.(*ConversionError).Issues {
			check.add(issue.Code, issue.Path, issue.Capability, issue.Reason)
		}
	}
}

func (check *capabilityCheck) addPath(code IssueCode, path diagnosticPath, capability Capability, reason string) {
	check.add(code, path.String(), capability, reason)
}
func (check *capabilityCheck) requirePath(capability Capability, path diagnosticPath) {
	if !check.target.Capabilities[capability] {
		check.addPath(UnsupportedCapability, path, capability, "target does not declare this capability")
	}
}
func (check *capabilityCheck) requireNamePath(value Value, path diagnosticPath) {
	var name string
	if err := value.Decode(&name); err != nil || name == "" || value.IsNull() {
		check.addPath(InvalidInput, path, "", "a nonempty string is required")
	}
}
func (check *capabilityCheck) nativePath(native *Native, path diagnosticPath) {
	if native == nil || !CanPreserveNative(native.Source, check.target) {
		check.addPath(UnsupportedNative, path, NativeExtensionsCapability, "opaque content lacks compatible native provenance")
		return
	}
	if !CheckScope(native.Source.Scope, check.target.Scope) {
		check.addPath(ResourceScopeMismatch, path, "", "native scope differs from target")
	}
}
func (check *capabilityCheck) metadataSnapshotPath(metadata []ResponseMetadata, path diagnosticPath) {
	for index, field := range metadata {
		location := path.index(index)
		// On failure re-run with the real path: nested validators own their
		// precise path overrides and wording. Success never formats a path.
		if validateCoreMetadataValue(field, "") != nil {
			check.metadataValue(field, location.String())
		}
		if field.Update != "" {
			check.addPath(InvalidInput, location.suffix("/update"), "", "metadata snapshots cannot carry update instructions")
		}
	}
}

func (check *capabilityCheck) content(nodes []Node, path string, depth int, isServerArtifact bool) {
	var buffer [256]byte
	lazy := append(diagnosticPath(buffer[:0]), path...)
	check.contentPath(nodes, lazy, depth, isServerArtifact)
}

func (check *capabilityCheck) call(node Node, path string) {
	var buffer [256]byte
	lazy := append(diagnosticPath(buffer[:0]), path...)
	check.callPath(node, lazy)
}

func (check *capabilityCheck) result(node Node, path string) {
	var buffer [256]byte
	lazy := append(diagnosticPath(buffer[:0]), path...)
	check.resultPath(node, lazy)
}

func (check *capabilityCheck) cache(intents []CacheIntent, path string) {
	var buffer [256]byte
	lazy := append(diagnosticPath(buffer[:0]), path...)
	check.cachePath(intents, lazy)
}

func (check *capabilityCheck) resources(resources []Resource, path string) {
	var buffer [256]byte
	lazy := append(diagnosticPath(buffer[:0]), path...)
	check.resourcesPath(resources, lazy)
}

// --- cache_synthesis.go ---

const maxCacheBreakpoints = 4

// SynthesizeCacheBreakpoints adds structural cache breakpoints to a decoded
// request when the target declares cache.breakpoints and the caller left room
// under the provider limit. It returns the number placed.
//
// The placement is structural, not content-derived: the provider's cache
// hierarchy is tools -> system -> messages, so marking the last entry of each
// section caches the longest stable prefix without pinning content that varies
// per turn. Caller markers are preserved verbatim; a slot that already carries
// one is skipped because one wire location expresses one policy.
//
// This is opt-in at the call site. It runs after decode and before encode, so
// every adapter observes the same request.
func SynthesizeCacheBreakpoints(request *Request, target CapabilitySet, options EvaluationContext) int {
	if request == nil || !target[CacheBreakpointsCapability] {
		return 0
	}
	return synthesizeCacheRegions(request, nil, func(system bool) *[]CacheIntent {
		node := anchorNode(request.Content, system)
		if node == nil {
			return nil
		}
		return &node.Cache
	}, options)
}

func synthesizeCacheRegions(request *Request, content requestCacheRegions, anchor func(bool) *[]CacheIntent, options EvaluationContext) int {
	existing := countRegionalCacheBreakpoints(request, content)
	if existing >= maxCacheBreakpoints {
		// A caller above the provider limit is the provider's to reject. Record
		// it so the excess is visible instead of silently trimmed.
		if existing > maxCacheBreakpoints {
			options.Diagnostics.Add(ConversionIssue{
				Code: UnsupportedCapability, Severity: SeverityWarning, Protocol: options.Identity(),
				Direction: EncodeRequest, Stage: "synthesis", Path: "/cache",
				Reason:     "caller supplied more cache breakpoints than the provider accepts",
				Suggestion: "Reduce the caller's own breakpoints; synthesis never edits a marker it did not place.",
			})
		}
		return 0
	}
	budget := maxCacheBreakpoints - existing
	injected := 0
	place := func(host *[]CacheIntent) {
		if budget <= 0 || len(*host) > 0 {
			return
		}
		*host = append(*host, CacheIntent{Kind: "breakpoint", Location: "block", Value: ephemeralPolicy()})
		budget--
		injected++
	}
	// Tools sit earliest in the prefix, so the last tool is the stablest anchor.
	if count := len(request.Tools); count > 0 {
		tool := &request.Tools[count-1].Cache
		if len(*tool) == 0 && budget > 0 {
			*tool = append(*tool, CacheIntent{Kind: "breakpoint", Location: "tool", Value: ephemeralPolicy()})
			budget--
			injected++
		}
	}
	if selected := anchor(true); selected != nil {
		place(selected)
	}
	// The message tail extends the prefix past system; it is the anchor the
	// provider itself advances under automatic caching.
	if selected := anchor(false); selected != nil {
		place(selected)
	}
	return injected
}

// anchorNode returns the node that owns the wire cache_control for a message.
// Only block-level intent reaches the wire: a message envelope drops it, and a
// system envelope rejects it outright. The anchor is therefore the last
// cacheable child, and a message with no such child yields nothing.
func anchorNode(nodes []Node, system bool) *Node {
	index := len(nodes) - 1
	if system {
		index = lastSystemIndex(nodes)
	}
	if index < 0 {
		return nil
	}
	node := &nodes[index]
	for child := len(node.Children) - 1; child >= 0; child-- {
		if isCacheableBlock(node.Children[child]) {
			return &node.Children[child]
		}
	}
	if node.Kind == MessageNode {
		// A system message with no cacheable child has nowhere to carry a
		// marker; a conversation message is escalated by the child loop above.
		return nil
	}
	return node
}

// A reasoning block carries provider state that changes every turn, so a cache
// boundary on one would never match a later prefix.
func isCacheableBlock(node Node) bool {
	return node.Kind != ReasoningNode
}

func lastSystemIndex(nodes []Node) int {
	for index := len(nodes) - 1; index >= 0; index-- {
		if nodes[index].Kind == MessageNode && roleName(nodes[index]) == "system" {
			return index
		}
	}
	return -1
}

func roleName(node Node) string {
	var role string
	if err := node.Role.Decode(&role); err != nil {
		return ""
	}
	return role
}

func countRegionalCacheBreakpoints(request *Request, content requestCacheRegions) int {
	count := 0
	_ = walkRequestCaches(request, content, func(intents *[]CacheIntent, _ diagnosticPath) error {
		count += len(*intents)
		return nil
	})
	return count
}

// The provider's default breakpoint policy. Only the type is set; TTL is left
// to the caller's own markers and the provider default.
func ephemeralPolicy() Value {
	value, _ := EncodeValue(map[string]any{"type": "ephemeral"})
	return value
}

// --- reasoning.go ---

func CanonicalReasoning(node Node) Node {
	if node.Kind != ReasoningNode || node.ReasoningForm != StructuredReasoning || !node.Payload.IsZero() {
		return node
	}
	if node.ReasoningContent == nil {
		node.ReasoningForm = SummaryReasoning
		return node
	}
	if len(node.Children) != 0 || len(node.ReasoningContent) > 1 {
		return node
	}
	if len(node.ReasoningContent) == 1 {
		part := node.ReasoningContent[0]
		if !PlainReasoningTextPart(part) {
			return node
		}
		node.Payload = part.Payload
	}
	node.ReasoningForm, node.ReasoningContent = "", nil
	return node
}

// PlainReasoningTextPart excludes fields that would be lost by unwrapping.
func PlainReasoningTextPart(part Node) bool {
	if part.Kind != TextNode || part.Payload.IsZero() || part.Payload.IsNull() {
		return false
	}
	var text string
	return part.Payload.Decode(&text) == nil && part.ReasoningForm == "" && part.ReasoningContent == nil &&
		part.Role.IsZero() && part.ID.IsZero() && part.CallID.IsZero() && part.Name.IsZero() && part.Status.IsZero() &&
		part.Input == nil && len(part.Children) == 0 && len(part.Cache) == 0 && len(part.Resources) == 0 &&
		len(part.Attributes) == 0 && len(part.Metadata) == 0
}

// --- reasoning_capabilities.go ---

type ReasoningCapabilities struct {
	Kind               string   `json:"kind"`
	DisabledLevels     []string `json:"disabledLevels,omitempty"`
	BetweenToolsLevels []string `json:"betweenToolsLevels,omitempty"`
	Levels             []string `json:"levels,omitempty"`
	Disable            bool     `json:"disable"`
	Manual             bool     `json:"manual,omitempty"`
	Interleaved        bool     `json:"interleaved,omitempty"`
	MinBudget          int64    `json:"minBudget,omitempty"`
	MaxBudget          int64    `json:"maxBudget,omitempty"`
	MaxOutputTokens    int64    `json:"maxOutputTokens,omitempty"`
	DefaultEffort      string   `json:"defaultEffort,omitempty"`
	DefaultMode        string   `json:"defaultMode,omitempty"`
	Source             string   `json:"source,omitempty"`
}

func (cap ReasoningCapabilities) Validate() error {
	if !slices.Contains([]string{"unknown", "none", "budget", "level", "adaptive"}, cap.Kind) || cap.MinBudget < 0 || cap.MaxBudget < 0 || cap.MaxOutputTokens < 0 || (cap.MaxBudget > 0 && cap.MaxBudget < cap.MinBudget) {
		return fmt.Errorf("invalid reasoning capability kind or bounds")
	}
	if (cap.Kind == "level" || cap.Kind == "adaptive") && len(cap.Levels) == 0 {
		return fmt.Errorf("level capability requires supported levels")
	}
	if cap.DefaultEffort != "" && !slices.Contains(cap.Levels, cap.DefaultEffort) {
		return fmt.Errorf("default effort must be a supported level")
	}
	if !slices.Contains([]string{"", "enabled", "disabled", "auto"}, cap.DefaultMode) {
		return fmt.Errorf("invalid default thinking mode")
	}
	seen := map[string]bool{}
	for _, level := range cap.Levels {
		if !slices.Contains([]string{"minimal", "low", "medium", "high", "xhigh", "max"}, level) || seen[level] {
			return fmt.Errorf("invalid or duplicate reasoning level %q", level)
		}
		seen[level] = true
	}
	for _, level := range append(slices.Clone(cap.DisabledLevels), cap.BetweenToolsLevels...) {
		if !slices.Contains(cap.Levels, level) {
			return fmt.Errorf("mode-specific levels must be supported effort levels")
		}
	}
	return nil
}

// --- reasoning_controls.go ---

const ReasoningControlsFeature = "conversion.reasoning.v1"

// Core reasoning checks have no intrinsic wire direction. The request boundary
// supplies it; they must not identify a request failure as an upstream event.
func reasoningValidationIssue(code IssueCode, path, reason string) error {
	return &ConversionError{Issues: []ConversionIssue{{
		Code: code, Severity: SeverityError, Stage: "request.validation",
		Path: path, Reason: reason, Suggestion: fmt.Sprintf("correct the request controls or declared %s rule", path),
	}}}
}

// ReasoningIntent keeps independent controls independent: Anthropic effort
// also affects generation when thinking is disabled or a budget is present.
type ReasoningIntent struct {
	Mode        string `json:"mode,omitempty"`
	Effort      Value  `json:"effort,omitzero"`
	EffortScope string `json:"effortScope,omitempty"`
	Budget      Value  `json:"budget,omitzero"`
	Summary     Value  `json:"summary,omitzero"`
	Interleaved bool   `json:"interleaved,omitempty"`
	// HistoryRetention controls supplied history independently of new generation.
	HistoryRetention Value `json:"historyRetention,omitzero"`
}

func controlPresent(v Value) bool { return !v.IsZero() && !v.IsNull() }
func controlText(v Value) string  { var s string; _ = v.Decode(&s); return s }
func controlInt(v Value) int64    { var n int64; _ = v.Decode(&n); return n }
func ValidateReasoningIntent(r *ReasoningIntent) error {
	if r == nil {
		return nil
	}
	if !r.HistoryRetention.IsZero() && !r.HistoryRetention.IsString("all") {
		return reasoningValidationIssue(InvalidInput, "/reasoning/historyRetention", "history retention must be all when present")
	}
	if !slices.Contains([]string{"", "enabled", "disabled", "auto", "between_tools"}, r.Mode) {
		return reasoningValidationIssue(InvalidInput, "/reasoning/mode", "unknown thinking mode")
	}
	if controlPresent(r.Effort) {
		var effort string
		if r.Effort.Decode(&effort) != nil || !slices.Contains([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, effort) {
			return reasoningValidationIssue(InvalidInput, "/reasoning/effort", "unknown or non-string effort")
		}
		if r.EffortScope != "reasoning" && r.EffortScope != "generation" {
			return reasoningValidationIssue(InvalidInput, "/reasoning/effortScope", "effort requires its reasoning or generation scope")
		}
	}
	if controlPresent(r.Budget) {
		var budget int64
		if r.Budget.Decode(&budget) != nil || budget < -1 {
			return reasoningValidationIssue(InvalidInput, "/reasoning/budget", "budget must be an integer >= -1 without overflow")
		}
	}
	if controlPresent(r.Budget) && ((r.Mode == "disabled" && controlInt(r.Budget) != 0) || (r.Mode == "auto" && controlInt(r.Budget) != -1)) {
		return reasoningValidationIssue(InvalidInput, "/reasoning/budget", "budget conflicts with thinking mode")
	}
	if controlPresent(r.Effort) && r.EffortScope == "reasoning" && r.Mode == "disabled" && controlText(r.Effort) != "none" {
		return reasoningValidationIssue(InvalidInput, "/reasoning/effort", "reasoning effort conflicts with disabled mode")
	}
	if controlPresent(r.Budget) && r.Mode == "enabled" && controlInt(r.Budget) <= 0 {
		return reasoningValidationIssue(InvalidInput, "/reasoning/budget", "enabled thinking requires a positive budget")
	}
	if r.Interleaved && (r.Mode != "enabled" || !controlPresent(r.Budget) || controlInt(r.Budget) <= 0) {
		return reasoningValidationIssue(InvalidInput, "/reasoning/interleaved", "interleaved thinking requires manual thinking with a positive budget")
	}
	if controlPresent(r.Summary) {
		var summary string
		if r.Summary.Decode(&summary) != nil || !slices.Contains([]string{"auto", "concise", "detailed", "summarized", "omitted", "updates"}, summary) {
			return reasoningValidationIssue(InvalidInput, "/reasoning/summary", "unknown or non-string summary preference")
		}
	}
	return nil
}

// --- server_tool.go ---

func (check *capabilityCheck) serverToolPath(node Node, path diagnosticPath) {
	check.requirePath(ServerToolsCapability, path)
	check.requireNamePath(node.Name, path.suffix("/name"))
	for _, field := range []struct {
		name  string
		value Value
	}{{"id", node.ID}, {"status", node.Status}} {
		if !field.value.IsZero() {
			check.requireNamePath(field.value, path.suffix("/").suffix(field.name))
		}
	}
	if !node.CallID.IsZero() {
		check.addPath(InvalidInput, path.suffix("/callId"), ServerToolsCapability, "upstream execution does not request a client tool result")
	}
	if node.Input == nil {
		return
	}
	switch node.Input.Kind {
	case JSONInput:
	case TextInput:
		if !node.Input.Value.IsZero() && !node.Input.Value.IsStringValue() {
			check.addPath(InvalidInput, path.suffix("/input/value"), ServerToolsCapability, "observed text input must be a string when present")
		}
	default:
		check.addPath(InvalidInput, path.suffix("/input/kind"), ServerToolsCapability, "observed input requires a JSON or text kind")
	}
}

func (check *capabilityCheck) serverTool(node Node, path string) {
	var buffer [256]byte
	check.serverToolPath(node, append(diagnosticPath(buffer[:0]), path...))
}

func (check *capabilityCheck) serverToolHeader(node Node, path string) {
	if node.Status.IsZero() || !node.Payload.IsZero() || node.Input != nil || len(node.Children) != 0 ||
		len(node.Resources) != 0 || node.Native != nil || len(node.Attributes) != 0 || len(node.Cache) != 0 ||
		len(node.Metadata) != 0 || !node.Role.IsZero() || !node.CallID.IsZero() || node.ReasoningForm != "" || node.ReasoningContent != nil {
		check.add(InvalidInput, path, ServerToolsCapability, "server progress requires a status and only identity and source fields")
		return
	}
	check.serverTool(node, path)
}

func (replay *EventReplay) consumeServerTool(key string, item *replayItem, event streamItemInput) error {
	if !event.CallID.IsZero() {
		return streamIssue(InvalidAssociation, "/callId", "upstream execution cannot acquire a client call identity")
	}
	isHeader := event.Type == ItemDelta && event.Item != nil
	for _, metadata := range event.Metadata {
		if metadata.Location != "response" && metadata.Location != "usage" {
			return streamIssue(UnsupportedCapability, metadata.Path, "server item metadata belongs in its declared execution snapshot")
		}
	}
	if event.Item != nil {
		if !isHeader || !event.Item.ID.IsZero() {
			if item.wireID.IsZero() {
				item.wireID = Value{raw: strings.Clone(event.Item.ID.raw)}
			} else if !equalValues(item.wireID, event.Item.ID) {
				return streamIssue(InvalidAssociation, "/item/id", "server execution identity changed")
			}
		}
		name, err := readString(event.Item.Name)
		if err != nil {
			return err
		}
		if item.name == "" {
			item.name = strings.Clone(name)
		} else if item.name != name {
			return streamIssue(InvalidAssociation, "/item/name", "server execution name changed")
		}
		if isHeader {
			return nil // Progress does not replace input or complete the item.
		}
		if event.Item.Input != nil {
			if item.input != "" && item.input != event.Item.Input.Kind {
				return streamIssue(InvalidAssociation, "/item/input/kind", "observed server input kind changed")
			}
			item.input = event.Item.Input.Kind
		} else if item.input != "" {
			return streamIssue(InvalidAssociation, "/item/input", "server snapshot removed its observed input")
		}
	}
	value := event.Delta
	isSnapshot := event.Type != ItemDelta
	if isSnapshot {
		value = Value{}
		if event.Item != nil && event.Item.Input != nil && item.input == TextInput {
			value = event.Item.Input.Value
		}
		if event.Item != nil && item.input == TextInput && value.IsZero() && replay.state.texts[key] != nil {
			return streamIssue(InvalidAssociation, "/item/input/value", "server snapshot removed already observed text input")
		}
	} else if item.input != TextInput {
		return streamIssue(UnsupportedCapability, "/delta", "server input deltas require a declared text input")
	}
	if !value.IsZero() {
		text, err := readString(value)
		if err != nil {
			return err
		}
		if _, err := replay.state.TrackText(key, text, isSnapshot); err != nil {
			return err
		}
	}
	return nil
}
