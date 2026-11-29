// Package diagnostic defines protocol identity, direction, scope, capability,
// and structured diagnostic/error contracts shared across compiler, runtime,
// streaming, and verification layers.
package diagnostic

// Direction identifies independently implemented wire operations.
type Direction string

const (
	DecodeRequest       Direction = "decode_request"
	EncodeRequest       Direction = "encode_request"
	DecodeResponse      Direction = "decode_response"
	EncodeResponse      Direction = "encode_response"
	DecodeEvent         Direction = "decode_event"
	EncodeEvent         Direction = "encode_event"
	DecodeClientEvent   Direction = "decode_client_event"
	EncodeUpstreamEvent Direction = "encode_upstream_event"
)

// Identity separates wire compatibility from a user-selected definition ID.
type Identity struct {
	Family       string `json:"family"`
	WireVersion  string `json:"wireVersion"`
	DefinitionID string `json:"definitionId"`
	Revision     string `json:"revision"`
}

// Scope restricts reuse of provider, account, model and session resources.
// Account holds an opaque account identifier, never an API credential.
type Scope struct {
	Provider string `json:"provider,omitempty"`
	Account  string `json:"account,omitempty"`
	Model    string `json:"model,omitempty"`
	Session  string `json:"session,omitempty"`
}

// Capability is an independently verifiable semantic feature.
type Capability string

const (
	TextCapability                      Capability = "text"
	OutputConstraintsCapability         Capability = "output.constraints"
	FunctionToolsCapability             Capability = "tools.function"
	FreeTextToolsCapability             Capability = "tools.free_text"
	ServerToolsCapability               Capability = "tools.server"
	NativeExtensionsCapability          Capability = "native_extensions"
	ControlStateCapability              Capability = "control.state"
	ImagesCapability                    Capability = "images"
	AudioCapability                     Capability = "audio"
	VideoCapability                     Capability = "video"
	DocumentsCapability                 Capability = "documents"
	ReasoningCapability                 Capability = "reasoning"
	ReasoningHistoryRetentionCapability Capability = "reasoning.history_retention"
	SignaturesCapability                Capability = "reasoning.signatures"
	EncryptedReasoningCapability        Capability = "reasoning.encrypted"
	CacheBreakpointsCapability          Capability = "cache.breakpoints"
	CacheKeysCapability                 Capability = "cache.keys"
	CacheRetentionCapability            Capability = "cache.retention"
	CacheResourcesCapability            Capability = "cache.resources"
	CacheOptionsCapability              Capability = "cache.options"
	CachePrewarmCapability              Capability = "cache.prewarm"
	SessionsCapability                  Capability = "sessions"
	RealtimeMediaCapability             Capability = "media.realtime"
	AsyncJobsCapability                 Capability = "tasks.async"
	UsageCapability                     Capability = "usage"
)

// CapabilitySet contains only features supported in the checked direction.
type CapabilitySet map[Capability]bool
