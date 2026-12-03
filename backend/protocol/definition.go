package protocol

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/bytedance/sonic/decoder"
	"github.com/elysia-api/backend/internal/jsonutil"
	"github.com/invopop/jsonschema"
)

// --- definition.go ---

const CompilerVersion = "3.0.0"

// Preset protocol identifiers. Presets ship with the engine, are read-only for
// authoring, and are refreshed to the shipped revision on every startup;
// customization starts from a copy under a new ID.
const (
	PresetChatCompletionsID = "openai-chat-completions"
	PresetResponsesID       = "openai-responses"
	PresetAnthropicID       = "anthropic-messages"
	PresetGeminiID          = "google-generate-content"
)

// IsPresetProtocolID reports whether the identifier belongs to a built-in
// preset and is therefore exempt from user authoring.
func IsPresetProtocolID(id string) bool {
	switch id {
	case PresetChatCompletionsID, PresetResponsesID, PresetAnthropicID, PresetGeminiID:
		return true
	default:
		return false
	}
}

// Transport identifies framing and connection lifecycle, never content shape.
type Transport string

const (
	HTTPJSON  Transport = "http_json"
	SSE       Transport = "sse"
	NDJSON    Transport = "ndjson"
	WebSocket Transport = "websocket"
)

// NativePolicy controls native replay. A family name alone never authorizes
// cross-account resources, signatures or unregistered semantic capabilities.
type NativePolicy struct {
	Preserve bool `json:"preserve"`
	// ArrayKeys maps a wire array pointer to an item identity pointer. Explicit
	// identities let edits and reordering retain each item's own extensions.
	ArrayKeys map[string]string `json:"arrayKeys,omitempty"`
}

// Operation declares a relative endpoint and independently selected mappings.
// The gateway supplies credentials and authorization outside this definition.
type Operation struct {
	// IsInterleavedThinking is derived from this operation's declared headers by
	// Mapping.headerControls, never inferred from a protocol name by the host.
	IsInterleavedThinking bool              `json:"-"`
	Kind                  string            `json:"kind"`
	Method                string            `json:"method"`
	Path                  string            `json:"path"`
	Transport             Transport         `json:"transport"`
	Request               Direction         `json:"request,omitempty"`
	Response              Direction         `json:"response,omitempty"`
	Headers               map[string]string `json:"headers,omitempty"`
	Query                 map[string]string `json:"query,omitempty"`
	Auth                  Credential        `json:"auth"`
	Framing               *Framing          `json:"framing,omitempty"`
	Task                  *TaskFlow         `json:"task,omitempty"`
	Session               *SessionConfig    `json:"session,omitempty"`
	Models                *ModelDiscovery   `json:"models,omitempty"`
	// Input constrains this operation's wire body independently of the shared
	// decoder, which may also serve inspection or token counting.
	Input *ValueSchema `json:"input,omitempty"`
}

// Credential selects supported credential injection; it contains no secret.
type Credential struct {
	Location string `json:"location"`
	Name     string `json:"name,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
}

// Framing defines end markers and optional SSE event names. JSON event bodies
// still use the same expression compiler as HTTP requests and responses.
type Framing struct {
	// IdleMillis bounds an HTTP stream read, including the initial response.
	// Zero uses DefaultStreamIdleMillis; this is not a total stream lifetime.
	IdleMillis    int      `json:"idleMillis,omitempty"`
	Done          []string `json:"done,omitempty"`
	EventName     string   `json:"eventName,omitempty"`
	EventNamePath string   `json:"eventNamePath,omitempty"`
	BinaryMedia   bool     `json:"binaryMedia,omitempty"`
}

// TaskFlow links separately declared submit/status/result/cancel operations.
// Uncertain submission behavior is owned by the transport, not expressions.
type TaskFlow struct {
	Status            string `json:"status"`
	Result            string `json:"result"`
	Cancel            string `json:"cancel,omitempty"`
	IdempotencyHeader string `json:"idempotencyHeader,omitempty"`
}

// TaskSample asserts status, receipt or control conversion for a linked flow.
// Purpose is submit/status/result/cancel; Kind is decode/encode/control.
type TaskSample struct {
	ID        string `json:"id"`
	Operation string `json:"operation"`
	Kind      string `json:"kind"`
	Purpose   string `json:"purpose"`
	Input     Value  `json:"input"`
	Expected  Value  `json:"expected"`
}

// Sample supplies offline evidence for an explicit direction and capability.
// Expected is required; a successful HTTP status cannot replace an assertion.
type Sample struct {
	ID            string       `json:"id"`
	Operation     string       `json:"operation,omitempty"`
	Direction     Direction    `json:"direction"`
	Capabilities  []Capability `json:"capabilities"`
	Input         Value        `json:"input"`
	Expected      Value        `json:"expected,omitzero"`
	ExpectedIssue IssueCode    `json:"expectedIssue,omitempty"`
	Context       Object       `json:"context,omitempty"`
	Scope         Scope        `json:"scope,omitzero"`
	Sequence      bool         `json:"sequence,omitempty"`
}

// SessionSample replays both independent directions in one ordered trace.
// Direction fixtures alone cannot prove cross-lane tool-result association.
type SessionSample struct {
	ID            string        `json:"id"`
	Operation     string        `json:"operation"`
	Model         Value         `json:"model,omitzero"`
	Steps         []SessionStep `json:"steps"`
	ExpectedIssue IssueCode     `json:"expectedIssue,omitempty"`
	Context       Object        `json:"context,omitempty"`
	Scope         Scope         `json:"scope,omitzero"`
}

// SessionStep asserts the exact result of one declared event direction.
type SessionStep struct {
	Direction Direction `json:"direction"`
	Input     Value     `json:"input"`
	Expected  Value     `json:"expected"`
}

// JSONType describes statically checkable expression and wire field types.
type JSONType string

const (
	AnyType     JSONType = "any"
	ObjectType  JSONType = "object"
	ArrayType   JSONType = "array"
	StringType  JSONType = "string"
	NumberType  JSONType = "number"
	IntegerType JSONType = "integer"
	BooleanType JSONType = "boolean"
	NullType    JSONType = "null"
)

// ValueSchema is the supported schema subset. Unknown schema keywords are
// errors instead of silently ignored validation claims.
type ValueSchema struct {
	Type         JSONType               `json:"type"`
	Required     []string               `json:"required,omitempty"`
	Properties   map[string]ValueSchema `json:"properties,omitempty"`
	Items        *ValueSchema           `json:"items,omitempty"`
	Enum         []Value                `json:"enum,omitempty"`
	AllowUnknown bool                   `json:"allowUnknown,omitempty"`
	Nullable     bool                   `json:"nullable,omitempty"`
}

// Expression is a finite, typed mapping tree. Per-operation field validation
// rejects unrelated keys; loops only traverse a bounded input array.
type Expression struct {
	present       expressionFieldMask
	unknownKeys   []string
	isCompactRead bool
	Op            string                   `json:"op"`
	Operation     string                   `json:"operation,omitempty"`
	Name          string                   `json:"name,omitempty"`
	Namespace     string                   `json:"namespace,omitempty"`
	KeyMode       string                   `json:"keyMode,omitempty"`
	From          string                   `json:"from,omitempty"`
	Path          string                   `json:"path,omitempty"`
	Value         Value                    `json:"value,omitzero"`
	Fields        map[string]Expression    `json:"fields,omitempty"`
	Items         []Expression             `json:"items,omitempty"`
	Source        *Expression              `json:"source,omitempty"`
	Body          *Expression              `json:"body,omitempty"`
	When          *Expression              `json:"when,omitempty"`
	Then          *Expression              `json:"then,omitempty"`
	Otherwise     *Expression              `json:"otherwise,omitempty"`
	Cases         map[string]Expression    `json:"cases,omitempty"`
	Values        map[string]Value         `json:"values,omitempty"`
	To            JSONType                 `json:"to,omitempty"`
	Key           string                   `json:"key,omitempty"`
	Keys          []string                 `json:"keys,omitzero"`
	Prefixes      []string                 `json:"prefixes,omitzero"`
	Policy        string                   `json:"policy,omitempty"`
	OnConflict    *MergeConflictDiagnostic `json:"onConflict,omitempty"`
	OnUnknown     *ObjectFieldDiagnostic   `json:"onUnknown,omitempty"`
	Diagnostic    *RejectDiagnostic        `json:"diagnostic,omitempty"`
	Reason        string                   `json:"reason,omitempty"`
	Ref           string                   `json:"ref,omitempty"`
	Required      bool                     `json:"required,omitempty"`
	Region        string                   `json:"region,omitempty" jsonschema:"enum=wire,enum=core,enum=schema,enum=value"`
	Scope         string                   `json:"scope,omitempty" jsonschema:"enum=node"`
	Domain        string                   `json:"domain,omitempty" jsonschema:"enum=item"`
}

// --- definition_decode.go ---

func (expression *Expression) UnmarshalJSON(raw []byte) error {
	text := strings.TrimSpace(unsafe.String(unsafe.SliceData(raw), len(raw)))
	if strings.HasPrefix(text, `"`) {
		var shorthand string
		if err := decodeContractText(strings.Clone(text), &shorthand); err != nil {
			return err
		}
		decoded, err := parseCompactRead(shorthand)
		if err != nil {
			return err
		}
		*expression = decoded
		return nil
	}
	previous := *expression
	*expression = Expression{}
	if expression.decodeFields(text) {
		expression.Value.raw = strings.Trim(expression.Value.raw, " \t\r\n")
		return nil
	}
	*expression = previous
	// Keep the strict codec's exact diagnostics and case-insensitive decoding
	// contract on malformed/unknown/mixed-case fields. This path is cold; valid
	// expressions never rescan child subtrees to discover field presence.
	type plain Expression
	var decoded plain
	if err := decodeContractText(strings.Clone(text), &decoded); err != nil {
		return err
	}
	decoded.Value.raw = strings.Trim(decoded.Value.raw, " \t\r\n")
	*expression = Expression(decoded)
	if text == "null" {
		return nil
	}
	for offset := skipJSONSpace(text, 1); text[offset] != '}'; {
		end := jsonStringEnd(text, offset)
		key, err := decodeObjectKey(text[offset:end])
		if err != nil {
			return err
		}
		if field := expressionFieldBits[key]; field != 0 {
			expression.present |= field
		} else {
			expression.unknownKeys = append(expression.unknownKeys, strings.Clone(key))
		}
		offset = skipJSONSpace(text, skipJSONSpace(text, end)+1)
		offset = skipJSONSpace(text, jsonValueEnd(text, offset))
		if text[offset] == ',' {
			offset = skipJSONSpace(text, offset+1)
		}
	}
	return nil
}

func (expression *Expression) decodeFields(text string) bool {
	if len(text) < 2 || text[0] != '{' {
		return false
	}
	reader := decoder.NewDecoder("")
	reader.SetOptions(decoder.OptionDisableUnknown | decoder.OptionUseNumber | decoder.OptionCopyString | decoder.OptionValidateString)
	for offset := skipJSONSpace(text, 1); offset < len(text); {
		if text[offset] == '}' {
			return offset == len(text)-1
		}
		if text[offset] != '"' {
			break
		}
		end := jsonStringEnd(text, offset)
		if end > len(text) || end <= offset+1 {
			break
		}
		key := text[offset+1 : end-1]
		if strings.Contains(key, `\`) || !utf8.ValidString(key) {
			var err error
			key, err = decodeObjectKey(text[offset:end])
			if err != nil {
				break
			}
		}
		target := expression.fieldTarget(key)
		if target == nil {
			break
		}
		expression.present |= expressionFieldBits[key]
		offset = skipJSONSpace(text, end)
		if offset >= len(text) || text[offset] != ':' {
			break
		}
		offset = skipJSONSpace(text, offset+1)
		reader.Reset(text[offset:])
		if err := reader.Decode(target); err != nil {
			break
		}
		offset = skipJSONSpace(text, offset+reader.Pos())
		if offset >= len(text) {
			break
		}
		if text[offset] == '}' {
			return offset == len(text)-1
		}
		if text[offset] != ',' {
			break
		}
		offset = skipJSONSpace(text, offset+1)
		if offset >= len(text) || text[offset] == '}' {
			break
		}
	}
	return false
}

func (expression *Expression) fieldTarget(key string) any {
	switch key {
	case "region":
		return &expression.Region
	case "scope":
		return &expression.Scope
	case "domain":
		return &expression.Domain
	case "op":
		return &expression.Op
	case "operation":
		return &expression.Operation
	case "name":
		return &expression.Name
	case "namespace":
		return &expression.Namespace
	case "keyMode":
		return &expression.KeyMode
	case "from":
		return &expression.From
	case "path":
		return &expression.Path
	case "value":
		return &expression.Value
	case "fields":
		return &expression.Fields
	case "items":
		return &expression.Items
	case "source":
		return &expression.Source
	case "body":
		return &expression.Body
	case "when":
		return &expression.When
	case "then":
		return &expression.Then
	case "otherwise":
		return &expression.Otherwise
	case "cases":
		return &expression.Cases
	case "values":
		return &expression.Values
	case "to":
		return &expression.To
	case "key":
		return &expression.Key
	case "keys":
		return &expression.Keys
	case "prefixes":
		return &expression.Prefixes
	case "policy":
		return &expression.Policy
	case "onConflict":
		return &expression.OnConflict
	case "onUnknown":
		return &expression.OnUnknown
	case "diagnostic":
		return &expression.Diagnostic
	case "reason":
		return &expression.Reason
	case "ref":
		return &expression.Ref
	case "required":
		return &expression.Required
	default:
		return nil
	}
}

// --- definition_encode.go ---

//go:generate go run ../internal/expressionencode

const (
	expressionJSONCapacity   = 256
	expressionMapKeyCapacity = 16
)

// Expression children share one append buffer; only opaque leaves use the codec.
type expressionJSONWriter struct {
	bytes []byte
	err   error
}

// MarshalJSON preserves the authored representation without encoding each child
// into a temporary JSON buffer. Compact-origin edits retain strict field checks.
func (expression Expression) MarshalJSON() ([]byte, error) {
	writer := expressionJSONWriter{bytes: make([]byte, 0, expressionJSONCapacity)}
	writer.appendExpression(expression)
	if writer.err != nil {
		return nil, writer.err
	}
	return writer.bytes, nil
}

func (writer *expressionJSONWriter) appendExpression(expression Expression) {
	if writer.err != nil {
		return
	}
	if expression.isCompactRead {
		if err := expression.checkCompactFields(); err != nil {
			writer.err = err
			return
		}
		if shorthand, canCompact := expression.formatCompactRead(); canCompact {
			writer.appendString(shorthand)
			return
		}
	}
	writer.appendObject(expression)
}

func (writer *expressionJSONWriter) appendExpressionMap(expressions map[string]Expression) {
	var storage [expressionMapKeyCapacity]string
	keys := storage[:0]
	for key := range expressions {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	writer.bytes = append(writer.bytes, '{')
	for index, key := range keys {
		if index > 0 {
			writer.bytes = append(writer.bytes, ',')
		}
		writer.appendString(key)
		writer.bytes = append(writer.bytes, ':')
		writer.appendExpression(expressions[key])
	}
	writer.bytes = append(writer.bytes, '}')
}

func (writer *expressionJSONWriter) appendExpressions(expressions []Expression) {
	writer.bytes = append(writer.bytes, '[')
	for index, expression := range expressions {
		if index > 0 {
			writer.bytes = append(writer.bytes, ',')
		}
		writer.appendExpression(expression)
	}
	writer.bytes = append(writer.bytes, ']')
}

func (writer *expressionJSONWriter) appendString(text string) {
	if plainJSONString(text) {
		writer.bytes = append(writer.bytes, '"')
		writer.bytes = append(writer.bytes, text...)
		writer.bytes = append(writer.bytes, '"')
		return
	}
	writer.appendEncodedValue(text)
}

func (writer *expressionJSONWriter) appendValue(value Value) {
	if writer.err != nil {
		return
	}
	writer.bytes = append(writer.bytes, compactValueString(value.raw)...)
}

func (writer *expressionJSONWriter) appendEncodedValue(value any) {
	if writer.err != nil {
		return
	}
	encoded, err := sonic.ConfigStd.Marshal(value)
	writer.err = err
	writer.bytes = append(writer.bytes, encoded...)
}

// --- definition_read.go ---

func parseCompactRead(shorthand string) (Expression, error) {
	source, rest, hasPointer := strings.Cut(shorthand, "/")
	if !strings.HasPrefix(source, "$") || !isCompactReadSource(source[1:]) {
		return Expression{}, fmt.Errorf("compact read requires an explicit input scope")
	}
	expression := Expression{Op: "read", From: source[1:], isCompactRead: true,
		present: expressionFieldBits["op"] | expressionFieldBits["from"] | expressionFieldBits["path"]}
	if expression.From == "binding" {
		if !hasPointer {
			return Expression{}, fmt.Errorf("compact binding read requires an escaped binding name")
		}
		var name string
		name, rest, hasPointer = strings.Cut(rest, "/")
		if name == "" {
			return Expression{}, fmt.Errorf("compact binding read requires a nonempty binding name")
		}
		pointer, err := parsePointer("/" + name)
		if err != nil {
			return Expression{}, fmt.Errorf("compact binding name: %w", err)
		}
		expression.Name = pointer[0]
		expression.present |= expressionFieldBits["name"]
	}
	if hasPointer {
		expression.Path = "/" + rest
	}
	if _, err := parsePointer(expression.Path); err != nil {
		return Expression{}, fmt.Errorf("compact read path: %w", err)
	}
	return expression, nil
}

func isCompactReadSource(source string) bool {
	switch source {
	case "input", "root", "item", "context", "runtime", "state", "binding":
		return true
	default:
		return false
	}
}

func (expression Expression) checkCompactFields() error {
	// An emptied binding name would disappear under omitempty after a scope edit.
	// Keep the compiler's authored-name rejection visible across serialization.
	if expression.Op == "read" && expression.From != "binding" && (expression.Name != "" || expression.present.has("name")) {
		return fmt.Errorf("/expression/name: name requires the binding scope")
	}
	for _, operation := range expressionOperations {
		if expression.Op == operation.Name {
			return checkExpressionFields(expression, operation, "/expression")
		}
	}
	return fmt.Errorf("compact expression has unknown operation %q", expression.Op)
}

func (expression Expression) formatCompactRead() (string, bool) {
	if expression.Op != "read" || expression.Required || !isCompactReadSource(expression.From) {
		return "", false
	}
	if _, err := parsePointer(expression.Path); err != nil {
		return "", false
	}
	if expression.From == "binding" {
		if expression.Name == "" {
			return "", false
		}
		return "$binding/" + escapePointer(expression.Name) + expression.Path, true
	}
	return "$" + expression.From + expression.Path, true
}

// --- definition_schema.go ---

const compactReadPattern = `^\$((input|root|item|context|runtime|state)(/([^~]|~[01])*)?|binding/([^~/]|~[01])+(/([^~]|~[01])*)?)$`

// JSONSchemaExtend advertises the two authored forms of the same expression.
func (Expression) JSONSchemaExtend(schema *jsonschema.Schema) {
	object := *schema
	object.AllOf = append(object.AllOf,
		&jsonschema.Schema{
			If: expressionSchemaField("op", "visit"),
			Then: &jsonschema.Schema{AllOf: []*jsonschema.Schema{
				expressionSchemaField("domain", itemDomain),
				expressionSchemaField("region", wireRegion, coreRegion, valueRegion),
			}},
			Else: &jsonschema.Schema{Not: &jsonschema.Schema{Required: []string{"domain"}}},
		},
		&jsonschema.Schema{
			If: expressionSchemaField("op", "reject"),
			Then: &jsonschema.Schema{If: &jsonschema.Schema{Required: []string{"scope"}},
				Then: expressionSchemaField("region", coreRegion),
				Else: &jsonschema.Schema{Not: &jsonschema.Schema{Required: []string{"region"}}}},
			Else: &jsonschema.Schema{Not: &jsonschema.Schema{Required: []string{"scope"}}},
		},
	)
	*schema = jsonschema.Schema{OneOf: []*jsonschema.Schema{
		&object,
		{Type: "string", Pattern: compactReadPattern,
			Description: "Compact optional read: $input/path, $root/path, $item/path, $context/path, $runtime/path, $state/slot/path, or $binding/escaped-name/path. Paths and binding names use RFC 6901 escaping. Scope permissions are checked during compilation."},
	}}
}

func expressionSchemaField(name string, values ...any) *jsonschema.Schema {
	properties := jsonschema.NewProperties()
	properties.Set(name, &jsonschema.Schema{Enum: values})
	return &jsonschema.Schema{Required: []string{name}, Properties: properties}
}

// --- mapping_error.go ---

func validateDiagnosticClassification(code IssueCode, stage, path string) error {
	if !slices.Contains([]IssueCode{InvalidInput, InvalidAssociation, UnsupportedCapability, ConversionRejected, UpstreamContractViolation}, code) {
		return fmt.Errorf("%s/code: unsupported diagnostic classification", path)
	}
	if stage != "wire" && stage != "evaluate" && stage != "runtime" {
		return fmt.Errorf("%s/stage: requires wire, evaluate or runtime", path)
	}
	return nil
}

func validateBoundaryDiagnostic(diagnostic RejectDiagnostic, path string) error {
	stage := diagnostic.Stage
	if stage == "" || stage == "stream" || stage == "decode" || stage == "decode.error" || stage == "decode.event" || stage == "wire.output" || stage == "request.validation" {
		stage = "wire"
	}
	if err := validateDiagnosticClassification(diagnostic.Code, stage, path); err != nil {
		return err
	}
	if diagnostic.Direction != "" && !slices.Contains(DirectionCatalog(), diagnostic.Direction) {
		return fmt.Errorf("%s/direction: unsupported direction", path)
	}
	if _, err := parsePointer(diagnostic.Path); err != nil {
		return locateMappingError(path+"/path", err)
	}
	return nil
}

// mappingError retains the innermost configuration location through nested
// expressions. Human-readable messages never need to be parsed by the editor.
type mappingError struct {
	path string
	err  error
}

func (failure *mappingError) Error() string { return failure.err.Error() }
func (failure *mappingError) Unwrap() error { return failure.err }

func locateMappingError(path string, err error) error {
	if err == nil {
		return nil
	}
	var located *mappingError
	if errors.As(err, &located) {
		return err
	}
	return &mappingError{path: path, err: err}
}

func mappingErrorPath(path string, err error) string {
	var located *mappingError
	if errors.As(err, &located) {
		return located.path
	}
	return path
}

// --- mapping_merge_error.go ---

type MergeConflictDiagnostic struct {
	Code       IssueCode `json:"code"`
	Stage      string    `json:"stage"`
	PathPrefix string    `json:"pathPrefix,omitempty"`
	Reason     string    `json:"reason"`
	Suggestion string    `json:"suggestion,omitempty"`
}

func compileMergeConflictDiagnostic(diagnostic *MergeConflictDiagnostic, path string) (*MergeConflictDiagnostic, error) {
	if diagnostic == nil {
		return nil, fmt.Errorf("%s: requires a diagnostic object", path)
	}
	if err := validateDiagnosticClassification(diagnostic.Code, diagnostic.Stage, path); err != nil {
		return nil, err
	}
	if _, err := parsePointer(diagnostic.PathPrefix); err != nil {
		return nil, fmt.Errorf("%s/pathPrefix: %w", path, err)
	}
	if strings.TrimSpace(diagnostic.Reason) == "" {
		return nil, fmt.Errorf("%s/reason: requires a static explanation", path)
	}
	copy := *diagnostic
	return &copy, nil
}

type mergeConflictDiagnosticError struct {
	diagnostic *MergeConflictDiagnostic
	conflict   *ObjectMergeConflictError
}

func (failure *mergeConflictDiagnosticError) Error() string { return failure.conflict.Error() }
func (failure *mergeConflictDiagnosticError) Unwrap() error { return failure.conflict }

func (failure *mergeConflictDiagnosticError) issue(identity Identity, direction Direction) ConversionIssue {
	diagnostic := failure.diagnostic
	return ConversionIssue{Code: diagnostic.Code, Severity: SeverityError, Protocol: identity, Direction: direction,
		Stage: diagnostic.Stage, Path: diagnostic.PathPrefix + failure.conflict.Path, Reason: diagnostic.Reason, Suggestion: diagnostic.Suggestion}
}

// --- protocol_package.go ---

const (
	// ProtocolPackageSchemaVersion identifies the independent spec/mapping format.
	ProtocolPackageSchemaVersion = 5
	// ProtocolCoreVersion identifies the core contract targeted by package mappings.
	ProtocolCoreVersion = 2
	// ProtocolDSLVersion identifies the declarative expression and effect language.
	ProtocolDSLVersion = 3
)

// ProtocolPackage binds a wire contract to an explicitly authored core mapping.
// Parsing a package does not activate it or supply verification evidence.
type ProtocolPackage struct {
	SchemaVersion int             `json:"schemaVersion"`
	Spec          ProtocolSpec    `json:"spec"`
	Mapping       ProtocolMapping `json:"mapping"`
}

// ProtocolStreamSpec describes external entities and lifecycle, independently of core mappings.
type ProtocolStreamSpec struct {
	Discriminator      string                                 `json:"discriminator"`
	DiscriminatorValue *Expression                            `json:"discriminatorValue,omitempty"`
	ResponseID         string                                 `json:"responseId"`
	ResponseIDValue    *Expression                            `json:"responseIdValue,omitempty"`
	InheritResponseID  bool                                   `json:"inheritResponseId,omitempty"`
	OptionalResponseID bool                                   `json:"optionalResponseId,omitempty"`
	Sequence           string                                 `json:"sequence,omitempty"`
	OptionalSequence   bool                                   `json:"optionalSequence,omitempty"`
	SequenceDiagnostic *RejectDiagnostic                      `json:"sequenceDiagnostic,omitempty"`
	SequenceReason     string                                 `json:"sequenceReason,omitempty"`
	Namespaces         map[string]ProtocolStreamNamespaceSpec `json:"namespaces,omitempty"`
	Entities           map[string]ProtocolStreamEntitySpec    `json:"entities,omitempty"`
	Lifecycle          ProtocolStreamLifecycleSpec            `json:"lifecycle"`
	Identities         []ProtocolStreamIdentitySpec           `json:"identities,omitempty"`
	State              map[string]ProtocolWireStateSlot       `json:"state,omitempty"`
	Events             map[string]ProtocolStreamEventSpec     `json:"events"`
}

// ProtocolStreamNamespaceSpec shares keys across externally named entity variants.
type ProtocolStreamNamespaceSpec struct {
	KeyType        JSONType `json:"keyType"`
	ContiguousKeys bool     `json:"contiguousKeys,omitempty"`
	KeyPath        string   `json:"keyPath,omitempty"`
}

// ProtocolStreamEntitySpec declares external payload and relation constraints.
type ProtocolStreamEntitySpec struct {
	Namespace       string                                      `json:"namespace"`
	Payload         string                                      `json:"payload"`
	CloseWithParent bool                                        `json:"closeWithParent,omitempty"`
	PayloadSchema   *ValueSchema                                `json:"payloadSchema,omitempty"`
	ParentEntities  []string                                    `json:"parentEntities,omitempty"`
	ParentNamespace string                                      `json:"parentNamespace,omitempty"`
	Identities      map[string]ProtocolStreamEntityIdentitySpec `json:"identities,omitempty"`
}

// ProtocolStreamEntityIdentitySpec fixes a supplied identity by start or finish.
type ProtocolStreamEntityIdentitySpec struct {
	Type       JSONType `json:"type"`
	RequiredAt string   `json:"requiredAt"`
	Comparison string   `json:"comparison,omitempty"`
	Unique     bool     `json:"unique,omitempty"`
	AllowEmpty bool     `json:"allowEmpty,omitempty"`
}

// ProtocolStreamLifecycleSpec makes terminal and unfinished-entity handling explicit.
type ProtocolStreamLifecycleSpec struct {
	EOF          string `json:"eof"`
	OpenEntities string `json:"openEntities"`
}

// ProtocolStreamValueSpec selects a value while retaining its external diagnostic path.
type ProtocolStreamValueSpec struct {
	Path  string      `json:"path"`
	Value *Expression `json:"value,omitempty"`
}

// ProtocolStreamIdentitySpec binds frame identities without interpreting their semantics.
type ProtocolStreamIdentitySpec struct {
	Path    string      `json:"path"`
	Type    JSONType    `json:"type"`
	When    *Expression `json:"when,omitempty"`
	Value   *Expression `json:"value,omitempty"`
	Key     *Expression `json:"key,omitempty"`
	KeyPath string      `json:"keyPath,omitempty"`
	// Namespace associates keyed aliases with an entity's existing state item.
	// Values and uniqueness remain independently checked and byte-accounted.
	Namespace  string            `json:"namespace,omitempty"`
	Comparison string            `json:"comparison,omitempty"`
	Unique     bool              `json:"unique,omitempty"`
	Diagnostic *RejectDiagnostic `json:"diagnostic,omitempty"`
}

// ProtocolStreamEventSpec applies ordered actions to one immutable external frame.
type ProtocolStreamEventSpec []ProtocolStreamActionSpec

// ProtocolStreamActionSpec observes an external lifecycle or updates declared state.
type ProtocolStreamActionSpec struct {
	Action               string                             `json:"action,omitempty"`
	ForEach              string                             `json:"foreach,omitempty"`
	As                   string                             `json:"as,omitempty"`
	IndexAs              string                             `json:"indexAs,omitempty"`
	Actions              []ProtocolStreamActionSpec         `json:"actions,omitempty"`
	Assertions           []WireAssertion                    `json:"assertions,omitempty"`
	Updates              map[string]Expression              `json:"updates,omitempty"`
	When                 *Expression                        `json:"when,omitempty"`
	ResponseID           string                             `json:"responseId,omitempty"`
	Entity               string                             `json:"entity,omitempty"`
	Namespace            string                             `json:"namespace,omitempty"`
	Key                  *ProtocolStreamValueSpec           `json:"key,omitempty"`
	Parent               *ProtocolStreamValueSpec           `json:"parent,omitempty"`
	Offset               *ProtocolStreamValueSpec           `json:"offset,omitempty"`
	Ordinal              *ProtocolStreamValueSpec           `json:"ordinal,omitempty"`
	Payload              *ProtocolStreamValueSpec           `json:"payload,omitempty"`
	Encoding             string                             `json:"encoding,omitempty"`
	Identities           map[string]ProtocolStreamValueSpec `json:"identities,omitempty"`
	Properties           *ProtocolStreamValueSpec           `json:"properties,omitempty"`
	ChildrenCount        *ProtocolStreamValueSpec           `json:"childrenCount,omitempty"`
	ChildrenNamespace    string                             `json:"childrenNamespace,omitempty"`
	SealPayload          bool                               `json:"sealPayload,omitempty"`
	RequireSealedPayload bool                               `json:"requireSealedPayload,omitempty"`
	Placeholder          bool                               `json:"placeholder,omitempty"`
	VerifyChildren       []string                           `json:"verifyChildren,omitempty"`
	VerifyCompleted      bool                               `json:"verifyCompleted,omitempty"`
	RequireVerified      []string                           `json:"requireVerified,omitempty"`
	RequireClosed        []string                           `json:"requireClosed,omitempty"`
	Implicit             bool                               `json:"implicit,omitempty"`
	AllowBeforeStart     bool                               `json:"allowBeforeStart,omitempty"`
	ResponseIndependent  bool                               `json:"responseIndependent,omitempty"`
	AfterTerminal        bool                               `json:"afterTerminal,omitempty"`
	FrameClass           string                             `json:"frameClass,omitempty"`
	Error                string                             `json:"error,omitempty"`
	Diagnostic           *RejectDiagnostic                  `json:"diagnostic,omitempty"`
}

// ProtocolMapping contains only declarative programs and their semantic effects.
// A v2 module or after mapping cannot be selected through this contract.
type ProtocolMapping struct {
	VerificationScopes []ProtocolVerificationScope            `json:"verificationScopes,omitempty"`
	Continuation       *ProtocolContinuationMapping           `json:"continuation,omitempty"`
	ConversionDefaults []ProtocolConversionDefault            `json:"conversionDefaults,omitempty"`
	FieldObservations  map[string]ProtocolFieldObservation    `json:"fieldObservations,omitempty"`
	CoreVersion        int                                    `json:"coreVersion"`
	DSLVersion         int                                    `json:"dslVersion"`
	Directions         map[Direction]ProtocolDirectionMapping `json:"directions"`
	Operations         map[string]ProtocolOperationMapping    `json:"operations"`
	Expressions        map[string]Expression                  `json:"expressions,omitempty"`
	Native             NativePolicy                           `json:"native"`
	Capabilities       CapabilitySet                          `json:"capabilities"`
	Limits             *Limits                                `json:"limits,omitempty"`
	Samples            []Sample                               `json:"samples"`
	ModelSamples       []ModelSample                          `json:"modelSamples,omitempty"`
	TokenCountSamples  []Sample                               `json:"tokenCountSamples,omitempty"`
	TaskSamples        []TaskSample                           `json:"taskSamples,omitempty"`
	SessionSamples     []SessionSample                        `json:"sessionSamples,omitempty"`
	Agent              *ProtocolAgentMapping                  `json:"agent,omitempty"`
	ModelPolicy        *ProtocolModelPolicy                   `json:"modelPolicy,omitempty"`
	HeaderControls     *ProtocolHeaderControls                `json:"headerControls,omitempty"`
}

// ProtocolDirectionMapping transforms one wire/core boundary without a codec module.
type ProtocolDirectionMapping struct {
	NativeReplay string `json:"nativeReplay,omitempty"`
	// NativeWhen selects replay using the wire, client intent, prior encoding
	// and committed output facts. It cannot mutate encoding or delivery.
	NativeWhen *Expression `json:"nativeWhen,omitempty"`
	Document   string      `json:"document"`
	// FinalDocument optionally selects a separate delivery contract for request,
	// response or event output. The rendering document still validates its output.
	// Document continues to constrain construction and native reconciliation.
	FinalDocument string `json:"finalDocument,omitempty"`
	// FinalCheck observes the final request wire and caller intent after all edits.
	// It cannot mutate either input or access stream state.
	FinalCheck     *Expression             `json:"finalCheck,omitempty"`
	DeliveryRanges []ProtocolDeliveryRange `json:"deliveryRanges,omitempty"`
	// SemanticRanges associates core response/event text and references before
	// encoding. Selectors read only identities, content and owned metadata.
	SemanticRanges []ProtocolDeliveryRange       `json:"semanticRanges,omitempty"`
	IsEventBatch   bool                          `json:"eventBatch,omitempty"`
	CanDeferEvents bool                          `json:"deferEvents,omitempty"`
	IsFrameBatch   bool                          `json:"frameBatch,omitempty"`
	State          map[string]ProtocolStateSlot  `json:"state,omitempty"`
	Indexes        map[string]ProtocolStateIndex `json:"indexes,omitempty"`
	Finalize       *Expression                   `json:"finalize,omitempty"`
	Observe        *Expression                   `json:"observe,omitempty"`
	// FailureObservation preserves declared upstream failure evidence when the
	// independent source contract rejects a frame. It cannot accept that frame.
	FailureObservation *Expression              `json:"failureObservation,omitempty"`
	Program            Expression               `json:"program"`
	Effects            []ProtocolSemanticEffect `json:"effects"`
	Capabilities       CapabilitySet            `json:"capabilities,omitzero"`
}

// ProtocolDeliveryRange associates final wire text with references in one
// declared coordinate system. Selectors are read-only and return record arrays.
type ProtocolDeliveryRange struct {
	Name    string     `json:"name"`
	Measure Expression `json:"measure"`
	Texts   Expression `json:"texts"`
	Ranges  Expression `json:"ranges"`
}

// ProtocolStateSlot retains one bounded value between events. All updates read
// the preceding event's state; an omitted result clears that slot. Initial is
// optional, so a declaration can distinguish an absent identity from JSON null.
type ProtocolStateSlot struct {
	Schema  ValueSchema `json:"schema"`
	Initial Value       `json:"initial,omitzero"`
	Update  Expression  `json:"update"`
}

// ProtocolWireStateSlot declares retained wire-validation state. state_update
// actions supply its updates; unlisted slots retain their preceding values.
// Retention is bounded by total bytes and declared slot count. Each updated
// value separately satisfies its schema and node/depth limits.
type ProtocolWireStateSlot struct {
	Schema  ValueSchema `json:"schema"`
	Initial Value       `json:"initial,omitzero"`
}

// ProtocolStateIndex declares one request-owned identity table with an explicit
// key equality mode. Values are ordinary JSON unless CanRetainSource preserves
// an existing captured provenance receipt. Native envelopes remain untrusted.
type ProtocolStateIndex struct {
	KeyMode         string      `json:"keyMode"`
	Policy          string      `json:"policy"`
	Schema          ValueSchema `json:"schema"`
	CanRetainSource bool        `json:"retainSource,omitempty"`
}

// ProtocolSemanticEffect declares how a program handles a core semantic location.
// Path addresses core data and Target addresses wire data. A warn effect uses
// Path only to locate its input advisory and cannot declare a Target. When observes
// the direction's input, one CacheIntent for cache_intents scope, or the
// selected Value leaf for request_field scope. A metadata reject condition reads
// each owned ResponseMetadata record, including nested history and snapshots.
// A node reject condition reads each Node; Path is relative to its actual owner.
// Default declares an equivalent
// target value; it does not authorize deletion of a different selected value.
// Declarations alone do not prove fidelity.
type ProtocolSemanticEffect struct {
	ID               string                   `json:"id"`
	Kind             string                   `json:"kind"`
	Path             string                   `json:"path"`
	Target           string                   `json:"target,omitempty"`
	When             *Expression              `json:"when,omitempty"`
	Reason           string                   `json:"reason,omitempty"`
	ReasonExpression *Expression              `json:"reasonExpression,omitempty"`
	Layout           *ProtocolAggregateLayout `json:"layout,omitempty"`
	ValueMapping     *ProtocolValueMapping    `json:"valueMapping,omitempty"`
	Scope            string                   `json:"scope,omitempty"`
	Regions          []string                 `json:"regions,omitempty"`
	Default          Value                    `json:"default,omitzero"`
	Severity         Severity                 `json:"severity,omitempty"`
	Diagnostic       *RejectDiagnostic        `json:"diagnostic,omitempty"`
}

// RejectDiagnostic classifies a declared rejection. Mapping effects supply their
// own direction and business path. Wire assertions may override both fields;
// reject expressions may override direction but use their own explicit path.
type RejectDiagnostic struct {
	Code       IssueCode `json:"code"`
	Stage      string    `json:"stage"`
	Suggestion string    `json:"suggestion,omitempty"`
	Direction  Direction `json:"direction,omitempty"`
	Path       string    `json:"path,omitempty"`
}

// ProtocolAggregateLayout partitions one wire object into a core owner.
// Fields maps wire member names to independent core member names; Remainder
// retains every other wire member. Labels identifies the closed core variant.
type ProtocolAggregateLayout struct {
	Remainder string            `json:"remainder"`
	Fields    map[string]string `json:"fields"`
	Labels    Object            `json:"labels"`
}

// Parsing is separate so CompilePackage can retain the single compilation's
// programs and validators instead of repeating validation after Decode.
func decodeProtocolPackage(raw []byte, limits Limits) (ProtocolPackage, error) {
	var document ProtocolPackage
	if err := limits.Validate(); err != nil {
		return document, err
	}
	limits = definitionLimits(limits)
	if len(raw) > limits.BufferBytes {
		return document, fmt.Errorf("protocol package exceeds buffer limit")
	}
	value, err := ParseValue(raw)
	if err != nil {
		return document, err
	}
	return decodeValidatedPackageSource(value, limits)
}

func decodeProtocolPackageValue(value Value, limits Limits) (ProtocolPackage, error) {
	if err := limits.Validate(); err != nil {
		return ProtocolPackage{}, err
	}
	limits = definitionLimits(limits)
	if value.Len() > limits.BufferBytes {
		return ProtocolPackage{}, fmt.Errorf("protocol package exceeds buffer limit")
	}
	if !jsonutil.ValidString(value.raw) {
		return ProtocolPackage{}, fmt.Errorf("invalid JSON value")
	}
	return decodeValidatedPackageSource(value, limits)
}

func decodeValidatedPackageSource(value Value, limits Limits) (ProtocolPackage, error) {
	var document ProtocolPackage
	if err := checkValueLimits(value, limits); err != nil {
		return document, err
	}
	if err := decodeContractText(value.raw, &document); err != nil {
		return document, err
	}
	return document, nil
}

func (document ProtocolPackage) compileContract(engineLimits Limits) (*Compiled, error) {
	return document.compileContractRegions(engineLimits, nil)
}

func (document ProtocolPackage) compileContractRegions(engineLimits Limits, migration *packageRegionMigration) (*Compiled, error) {
	return document.compileContractBound(engineLimits, migration, nil)
}

func (document ProtocolPackage) compileContractBound(engineLimits Limits, migration *packageRegionMigration, finalize func(*Compiled)) (*Compiled, error) {
	if err := engineLimits.Validate(); err != nil {
		return nil, err
	}
	if document.SchemaVersion != ProtocolPackageSchemaVersion {
		return nil, fmt.Errorf("/schemaVersion: expected %d", ProtocolPackageSchemaVersion)
	}
	if document.Mapping.CoreVersion != ProtocolCoreVersion || document.Mapping.DSLVersion != ProtocolDSLVersion {
		return nil, fmt.Errorf("/mapping: expected coreVersion %d and dslVersion %d", ProtocolCoreVersion, ProtocolDSLVersion)
	}
	spec, mapping := document.Spec, document.Mapping
	if len(mapping.Directions) == 0 && len(mapping.Operations) == 0 {
		return nil, fmt.Errorf("/mapping: protocol package requires mapping directions or operation programs")
	}
	limits := engineLimits
	if mapping.Limits != nil {
		limits = *mapping.Limits
		if err := limits.Validate(); err != nil {
			return nil, err
		}
		if limits.Depth > engineLimits.Depth || limits.Nodes > engineLimits.Nodes || limits.Mutations > engineLimits.Mutations || limits.StateItems > engineLimits.StateItems || limits.BufferBytes > engineLimits.BufferBytes {
			return nil, fmt.Errorf("/mapping/limits: cannot exceed engine limits")
		}
	}
	for _, capability := range sortedKeys(mapping.Capabilities) {
		if !slices.Contains(CapabilityCatalog(), capability) {
			return nil, fmt.Errorf("/mapping/capabilities: unknown capability %q", capability)
		}
	}
	for _, path := range sortedKeys(mapping.Native.ArrayKeys) {
		if !mapping.Native.Preserve {
			return nil, fmt.Errorf("/mapping/native: arrayKeys requires preserve")
		}
		for _, pointer := range []string{path, mapping.Native.ArrayKeys[path]} {
			if _, err := parsePointer(pointer); err != nil {
				return nil, fmt.Errorf("/mapping/native/arrayKeys: %w", err)
			}
		}
	}
	schemas := make(map[string]*wireSchemaPlan)
	wireSpec, err := spec.compileRegions(limits, schemas, migration)
	if err != nil {
		return nil, err
	}
	compiled := &Compiled{verification: &verificationMemo{}, identity: spec.Identity(), limits: limits, explicitLimits: mapping.Limits != nil || limits.BufferBytes != DefaultLimits().BufferBytes, native: mapping.Native, capabilities: mapping.Capabilities, operations: wireSpec.operations, operationSchemas: wireSpec.operationSchemas, mappings: map[Direction]compiledMapping{}, wireContracts: map[Direction]compiledWireContract{}, packagePlan: &compiledPackagePlan{coreVersion: mapping.CoreVersion, dslVersion: mapping.DSLVersion, effects: map[Direction][]compiledSemanticEffect{}}}
	expressions := newExpressionCompiler(limits, mapping.Expressions)
	expressions.packageRegions, expressions.regionMigration = true, migration
	expressions.schemaPlans = schemas
	expressions.streamDispositions = make(map[string]bool)
	for _, rule := range mapping.ConversionDefaults {
		if rule.StreamDisposition != nil {
			expressions.streamDispositions[rule.ID] = true
		}
	}
	for _, direction := range sortedKeys(mapping.Directions) {
		if !slices.Contains(DirectionCatalog(), direction) {
			return nil, fmt.Errorf("/mapping/directions/%s: unsupported package direction", direction)
		}
		entry := mapping.Directions[direction]
		wire, exists := wireSpec.resolvedDocuments[entry.Document]
		if !exists {
			return nil, fmt.Errorf("/mapping/directions/%s/document: requires a declared wire document", direction)
		}
		contract := wireSpec.documents[entry.Document]
		if contract.packageStream != nil && !isEventDirection(direction) {
			return nil, fmt.Errorf("/mapping/directions/%s/document: stream documents require an event direction", direction)
		}
		compiled.wireContracts[direction] = contract
		if err := compiled.bindFinalDocument(direction, entry, wireSpec.documents); err != nil {
			return nil, err
		}
		for _, capability := range sortedKeys(entry.Capabilities) {
			if !mapping.Capabilities[capability] {
				return nil, fmt.Errorf("/mapping/directions/%s/capabilities: undeclared capability %q", direction, capability)
			}
		}
		var outputNamespaces map[string]int
		if stream := compiled.selectFinalWireContract(direction).packageStream; stream != nil {
			outputNamespaces = stream.namespaceSlots
		}
		finalWire := wire
		if entry.FinalDocument != "" {
			finalWire = wireSpec.resolvedDocuments[entry.FinalDocument]
		}
		program, effects, err := compileProtocolProgram("/mapping/directions/"+string(direction), entry, direction, wire, finalWire, wireSpec.documentHashes, outputNamespaces, expressions, mapping.CoreVersion, mapping.DSLVersion)
		if err != nil {
			return nil, err
		}
		program.capabilities = mapping.Capabilities
		if entry.Capabilities != nil {
			program.capabilities = entry.Capabilities
		}
		compiled.mappings[direction], compiled.packagePlan.effects[direction] = program, effects
	}
	if err := compiled.bindPackageOperations(spec, mapping); err != nil {
		return nil, err
	}
	if err := compiled.compileHeaderControls(mapping.HeaderControls, expressions); err != nil {
		return nil, err
	}
	if err := compiled.compileContinuation(mapping.Continuation, expressions); err != nil {
		return nil, err
	}
	if err := compiled.compilePackageModelMappings(spec, mapping, wireSpec, expressions); err != nil {
		return nil, err
	}
	if err := compiled.compilePackageTaskMappings(spec, mapping, wireSpec, expressions); err != nil {
		return nil, err
	}
	if err := compiled.compilePackageAgent(mapping.Agent, expressions); err != nil {
		return nil, err
	}
	if err := compiled.compileModelPolicy(mapping.ModelPolicy, expressions); err != nil {
		return nil, err
	}
	if err := compiled.bindRequestProjection(document); err != nil {
		return nil, locateMappingError("/mapping/directions/encode_request/effects", err)
	}
	if err := compiled.compileConversionDefaults(mapping, expressions); err != nil {
		return nil, err
	}
	if err := compiled.compileTokenCounting(document, wireSpec, expressions); err != nil {
		return nil, err
	}
	if err := compiled.compileVerificationScopes(mapping.VerificationScopes, expressions); err != nil {
		return nil, err
	}
	for _, name := range sortedKeys(mapping.Expressions) {
		if !expressions.used[name] {
			return nil, fmt.Errorf("/mapping/expressions/%s: unreachable expression", name)
		}
	}
	if err := validateProtocolSamples(mapping, compiled.operations, limits); err != nil {
		return nil, err
	}
	if err := compiled.bindPackageIdentity(document); err != nil {
		return nil, err
	}
	for name, count := range compiled.packagePlan.tokenCounts {
		count.request.hash, count.request.definition = compiled.hash, compiled.definition
		identity, err := EncodeValue(struct{ Revision, Operation string }{compiled.hash, name})
		if err != nil {
			return nil, err
		}
		count.request.executionHash = hashValue(identity)
	}
	if finalize != nil {
		finalize(compiled)
		expressions.releaseGraph()
	} else {
		expressions.finalizeRuntimeExpressions()
	}
	return compiled, nil
}

func validateProtocolSamples(mapping ProtocolMapping, operations map[string]Operation, limits Limits) error {
	count := len(mapping.Samples) + len(mapping.ModelSamples) + len(mapping.TokenCountSamples) + len(mapping.TaskSamples) + len(mapping.SessionSamples)
	if mapping.Agent != nil {
		count += len(mapping.Agent.Samples)
	}
	if count > limits.StateItems {
		return fmt.Errorf("/mapping/samples: sample count exceeds fixture limit")
	}
	seen := map[string]bool{}
	for index, sample := range mapping.Samples {
		at := fmt.Sprintf("/mapping/samples/%d", index)
		if sample.ID == "" || seen[sample.ID] {
			return fmt.Errorf("%s/id: expected a unique nonempty sample ID", at)
		}
		seen[sample.ID] = true
		if _, exists := mapping.Directions[sample.Direction]; !exists {
			return fmt.Errorf("%s/direction: missing mapping direction", at)
		}
		if sample.Operation != "" {
			if _, exists := operations[sample.Operation]; !exists || (sample.Direction != DecodeRequest && sample.Direction != EncodeRequest) {
				return fmt.Errorf("%s/operation: requires a declared generation operation and a request direction", at)
			}
		}
		if sample.Input.IsZero() || (sample.Expected.IsZero() == (sample.ExpectedIssue == "")) {
			return fmt.Errorf("%s: requires input and expected output or issue", at)
		}
		if sample.Sequence && !isEventDirection(sample.Direction) {
			return fmt.Errorf("%s/sequence: requires an event direction", at)
		}
		for _, capability := range sample.Capabilities {
			if !mapping.Capabilities[capability] {
				return fmt.Errorf("%s/capabilities: undeclared capability %q", at, capability)
			}
		}
	}
	return checkSessionSamples(mapping.SessionSamples, operations, func(direction Direction) bool {
		_, exists := mapping.Directions[direction]
		return exists
	}, limits.StateItems, seen)
}
