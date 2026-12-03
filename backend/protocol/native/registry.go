package native

import "sync"

// ReceiptKind identifies a proven stream frame emitted by a pinned AOT native codec.
type ReceiptKind uint8

const (
	ReceiptNone ReceiptKind = iota
	ReceiptOpenAIChatTextDelta
	ReceiptAnthropicTextDelta
	ReceiptAnthropicThinkingDelta
	ReceiptAnthropicToolInputDelta
)

// RequestCodecConfig carries compile-time constants derived from a protocol
// package's spec.json and mapping.json by internal/protocolgen.
type RequestCodecConfig struct {
	ProtocolID        string
	RequiresMaxTokens bool
	DefaultMaxTokens  int64
}

// ResponseCodecConfig carries compile-time constants derived from a protocol
// package's spec.json and mapping.json by internal/protocolgen.
type ResponseCodecConfig struct {
	ProtocolID string
}

// AnthropicStreamConfig holds compile-time slot, index, and entity IDs
// extracted by internal/protocolgen from anthropic spec.json + mapping.json.
type AnthropicStreamConfig struct {
	DecodeSlotResponse     int
	DecodeIdxItems         int
	DecodeNSContentBlk     int
	DecodeEntTextBlock     int
	DecodeEntThinkingBlock int
	DecodeEntToolUseBlock  int
	EncodeSlotResponse     int
	EncodeSlotModel        int
	EncodeSlotHasFailed    int
	// EncodeSlotTerminal and EncodeSlotMessageContainer bound the steady-state
	// delta encoder: no frame follows a terminal, and a delta belongs to
	// the open message container.
	EncodeSlotTerminal         int
	EncodeSlotMessageContainer int
	EncodeIdxItems             int
	EncodeNSContentBlk         int
	EncodeEntTextBlock         int
	EncodeEntThinkingBlock     int
	EncodeEntToolUseBlock      int
}

// OpenAIChatStreamConfig holds compile-time slot, index, and entity IDs
// extracted by internal/protocolgen from openai-chat spec.json + mapping.json.
type OpenAIChatStreamConfig struct {
	DecodeSlotResponse    int
	DecodeSlotModel       int
	DecodeSlotStarted     int
	DecodeSlotCreated     int
	DecodeIdxItems        int
	DecodeNSChoiceContent int
	DecodeEntContent      int
	EncodeSlotAttributes  int
	EncodeSlotHasFailed   int
	EncodeSlotHasGlobalM  int
	EncodeSlotHasStarted  int
	EncodeSlotModel       int
	EncodeSlotResponse    int
	EncodeIdxTargetItems  int
	EncodeNSChoiceContent int
	EncodeEntContent      int
	EncodeDeliveryChannel int
}

// PackageMetadata exposes compiled package structure to internal/protocolgen
// so AOT code generation derives exact slot/index/entity constants from spec+mapping.
type PackageMetadata struct {
	PackageHash          string
	ProtocolID           string
	Family               string
	CoreVersion          int
	DecodeEventSlots     map[string]int
	DecodeEventIndexes   map[string]int
	EncodeEventSlots     map[string]int
	EncodeEventIndexes   map[string]int
	DecodeStreamNS       map[string]int
	DecodeStreamEntities map[string]int
	EncodeStreamNS       map[string]int
	EncodeStreamEntities map[string]int
	EncodeDeliveryRanges int
	DecodeOpName         string
	EncodeOpName         string
	RequiresMaxTokens    bool
}

// Registry maps exact cryptographic package hashes to AOT-generated native codecs.
type Registry[T any] struct {
	mu      sync.RWMutex
	entries map[string]T
}

// Register pins codec to its exact cryptographic packageHash.
func (r *Registry[T]) Register(packageHash string, codec T) {
	if packageHash == "" {
		return
	}
	r.mu.Lock()
	if r.entries == nil {
		r.entries = make(map[string]T)
	}
	r.entries[packageHash] = codec
	r.mu.Unlock()
}

// Lookup returns the registered codec for packageHash, if pinned.
func (r *Registry[T]) Lookup(packageHash string) (T, bool) {
	var zero T
	if packageHash == "" {
		return zero, false
	}
	r.mu.RLock()
	codec, ok := r.entries[packageHash]
	r.mu.RUnlock()
	return codec, ok
}
