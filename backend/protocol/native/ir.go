package native

// KernelKind identifies the structural codec family derived purely from a
// compiled protocol's AST, wire schema, and stream entity declarations
// (never from ProtocolID).
type KernelKind uint8

const (
	KernelGeneric KernelKind = iota
	KernelOpenAIChat
	KernelAnthropic
)

// FieldType classifies a top-level wire JSON field for single-pass SWAR decoding.
type FieldType uint8

const (
	FieldAny FieldType = iota
	FieldString
	FieldInt
	FieldNumber
	FieldBool
	FieldObject
	FieldArray
)

// RequestFieldSpec describes one top-level wire request field mapped to Core2.
type RequestFieldSpec struct {
	WireKey    string
	Type       FieldType
	Required   bool
	TargetSlot string // "model", "prompt", "param", "messages", "system"
	ParamName  string // Core2 /parameters/<ParamName> when TargetSlot == "param"
}

// RequestIR captures the protocol-agnostic flat request shape extracted from a
// compiled DSL 3 package's DecodeRequest/EncodeRequest AST and generate schema.
type RequestIR struct {
	Supported      bool
	EncodeDisabled bool
	ModelKey       string
	StreamKey      string
	PromptKey      string
	PromptRole     string
	MessagesKey    string
	MsgRoleKey     string
	MsgTextKey     string
	RequiredKeys   []string
	Fields         []RequestFieldSpec
	StaticLiterals map[string]string // sorted wire key -> exact raw JSON literal
	AllowUnknown   bool
	CanSpliceModel bool
	PreserveNative bool
}

// ResponseIR captures the protocol-agnostic flat response shape extracted from
// a compiled DSL 3 package's DecodeResponse/EncodeResponse AST.
type ResponseIR struct {
	Supported      bool
	EncodeDisabled bool
	IDKey          string
	ModelKey       string
	TextKey        string
	StatusStatic   string
	RequiredKeys   []string
	StaticLiterals map[string]string
	AllowUnknown   bool
	CanSpliceModel bool
	PreserveNative bool
}

// CompiledIR is the unified protocol-agnostic intermediate representation used
// by BOTH build-time AOT codegen (protocol/codegen) and runtime specialization
// for arbitrary user-authored custom protocols.
type CompiledIR struct {
	Metadata                PackageMetadata
	Kernel                  KernelKind
	SameProtocolPassthrough bool
	ContinuationMarker      string
	Request                 RequestIR
	Response                ResponseIR
	OpenAIChatStream        OpenAIChatStreamConfig
	AnthropicStream         AnthropicStreamConfig
}
