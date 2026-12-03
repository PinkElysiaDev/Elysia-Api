package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/internal/jsonutil"
	"github.com/elysia-api/backend/protocol/wire"
)

// --- value.go ---

type Value struct{ raw string }

// Match ConfigStd's decoder ownership/validation options while preserving
// interface numbers. Direct string decoding avoids streaming-buffer growth.
var numberValueDecoder = sonic.Config{UseNumber: true, CopyString: true, ValidateString: true}.Froze()

// Small codec results already have compact owned storage. Large codec results
// can expose a grown backing buffer through their immutable string; detach them
// so long-lived Values cannot retain excess encoder capacity.
func ownEncodedString(raw string) string {
	if len(raw) > 64<<10 {
		return strings.Clone(raw)
	}
	return raw
}

// ParseValue validates and copies one JSON value without converting numbers.
func ParseValue(raw []byte) (Value, error) {
	if !jsonutil.Valid(raw) {
		return Value{}, fmt.Errorf("invalid JSON value")
	}
	return Value{raw: string(raw)}, nil
}

// ParseValueText validates already-owned immutable JSON without copying it.
func ParseValueText(raw string) (Value, error) {
	if !jsonutil.ValidString(raw) {
		return Value{}, fmt.Errorf("invalid JSON value")
	}
	return Value{raw: raw}, nil
}

// ParseObservedValue is ParseValue with opt-in accounting at the actual parse and ownership boundary.
func ParseObservedValue(_ context.Context, _ Direction, raw []byte) (Value, error) {
	return ParseValue(raw)
}

// ParseObservedValueText validates immutable input without making an owned copy.
func ParseObservedValueText(_ context.Context, _ Direction, raw string) (Value, error) {
	return ParseValueText(raw)
}

// EncodeValue converts a Go value at an adapter boundary.
func EncodeValue(value any) (Value, error) {
	switch scalar := value.(type) {
	case bool:
		if scalar {
			return Value{raw: "true"}, nil
		}
		return Value{raw: "false"}, nil
	case string:
		return StringValue(scalar), nil
	}
	if encoded, handled := encodeValueContainer(value); handled {
		return encoded, nil
	}
	raw, err := sonic.ConfigStd.MarshalToString(value)
	if err != nil {
		return Value{}, err
	}
	return Value{raw: ownEncodedString(raw)}, nil
}

// StringValue constructs a JSON string; strings cannot fail JSON encoding.
func StringValue(value string) Value {
	if fixed, ok := fixedStringValue(value); ok {
		return fixed
	}
	// Frame metadata, item IDs and short text are usually plain ASCII. Build
	// their exact owned representation instead of acquiring a generic encoder
	// workspace for each scalar in the streaming pipeline. Complex/large text
	// retains the codec's Unicode, invalid-byte and HTML-escaping behavior.
	if len(value) <= 4096 && plainJSONString(value) {
		return Value{raw: `"` + value + `"`}
	}
	raw, _ := sonic.ConfigStd.MarshalToString(value)
	return Value{raw: ownEncodedString(raw)}
}

func plainJSONString(value string) bool { return wire.PlainJSONString(value) }

// IsString compares decoded string content without changing the stored wire bytes.
// Absent, null and non-string values never match, including an empty string.
func (value Value) IsString(expected string) bool {
	// A valid JSON string is empty only when its trimmed spelling is "".
	// Avoid decoding and copying entire text deltas for this common predicate.
	if expected == "" {
		return strings.TrimSpace(value.raw) == `""`
	}
	if value.IsNull() {
		return false
	}
	var text string
	return value.Decode(&text) == nil && text == expected
}

// IsZero reports absence, allowing the codec's omitzero to preserve null.
func (value Value) IsZero() bool { return value.raw == "" }

// IsNull reports an explicitly supplied JSON null.
func (value Value) IsNull() bool {
	raw := value.raw
	if raw == "null" {
		return true
	}
	if len(raw) <= 4 || (raw[0] > ' ' && raw[len(raw)-1] > ' ') {
		return false
	}
	return strings.TrimSpace(raw) == "null"
}

// IsObject reports the JSON container kind without decoding its fields.
func (value Value) IsObject() bool {
	if len(value.raw) == 0 {
		return false
	}
	if value.raw[0] == '{' {
		return true
	}
	if value.raw[0] > ' ' {
		return false
	}
	trimmed := strings.TrimSpace(value.raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// IsArray reports the JSON container kind without copying its contents.
func (value Value) IsArray() bool {
	if len(value.raw) == 0 {
		return false
	}
	if value.raw[0] == '[' {
		return true
	}
	if value.raw[0] > ' ' {
		return false
	}
	trimmed := strings.TrimSpace(value.raw)
	return len(trimmed) > 0 && trimmed[0] == '['
}

// IsStringValue reports a JSON string without decoding or copying it.
func (value Value) IsStringValue() bool {
	if len(value.raw) == 0 {
		return false
	}
	if value.raw[0] == '"' {
		return true
	}
	if value.raw[0] > ' ' {
		return false
	}
	trimmed := strings.TrimSpace(value.raw)
	return len(trimmed) > 0 && trimmed[0] == '"'
}

// Bytes returns a copy of the original JSON representation.
func (value Value) Bytes() []byte { return []byte(value.raw) }

func (value Value) observedBytes(_ context.Context, _ Direction, _ string) []byte {
	return value.Bytes()
}

// JSONString returns the immutable original JSON spelling without a byte copy.
// Callers retaining a small selection of a larger view must detach that selection.
func (value Value) JSONString() string { return value.raw }

// Len reports the encoded byte length without materializing a mutable copy.
func (value Value) Len() int { return len(value.raw) }

// Decode reads into a typed destination. Interface destinations receive
// json.Number, never float64, so integers larger than 2^53 remain exact.
func (value Value) Decode(target any) error {
	if value.IsZero() {
		return fmt.Errorf("cannot decode an absent value")
	}
	// Closed typed destinations cannot coerce numbers through interface{}.
	// Avoid a streaming decoder and its buffers for these single-value reads.
	switch typed := target.(type) {
	case *Object:
		if value.IsNull() {
			*typed = nil
			return nil
		}
		object, err := value.readObject()
		if err == nil {
			*typed = object
		}
		return err
	case *[]Value:
		items, err := value.readArray()
		if err == nil {
			*typed = items
		}
		return err
	case *string, *bool, *int, *int64, *uint64:
		if decodeScalarValue(value.raw, target) {
			return nil
		}
		// Uncertain spellings, type mismatches, overflow, malformed JSON and
		// nil destinations retain the codec's exact errors AND partial writes.
		return sonic.ConfigStd.UnmarshalFromString(value.raw, target)
	case *json.Number, *Request, *Response, *Event, *[]Event:
		return sonic.ConfigStd.UnmarshalFromString(value.raw, target)
	}
	return numberValueDecoder.UnmarshalFromString(value.raw, target)
}

// MarshalJSON encodes a present value. Use omitzero on optional struct fields;
// absent values inside arrays and maps are invalid rather than implicit null.
func (value Value) MarshalJSON() ([]byte, error) {
	if value.IsZero() {
		return nil, fmt.Errorf("absent JSON value requires omission")
	}
	return value.Bytes(), nil
}

// UnmarshalJSON retains the native representation, including explicit null.
func (value *Value) UnmarshalJSON(raw []byte) error {
	parsed, err := ParseValue(raw)
	if err != nil {
		return err
	}
	*value = parsed
	return nil
}

// Object holds fields with explicit presence. Omission means no map entry.
type Object map[string]Value

// ReadObject decodes an object while preserving every field's native JSON.
func (value Value) ReadObject() (Object, error) {
	return value.readObject()
}

// --- value_container.go ---

func (value Value) readObject() (Object, error) {
	return value.readObjectWithin(nil)
}

func (value Value) readObjectWithin(reader *valueReader) (Object, error) {
	return value.scanObjectFields(reader, nil)
}

// Public maps own their keys; private builders borrow within the input lifetime.
// Both paths fold the same decoded keys before consumers inspect the fields.
func (value Value) scanObjectFields(reader *valueReader, builder *objectFieldBuilder) (Object, error) {
	raw := strings.TrimSpace(value.raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, fmt.Errorf("expected JSON object")
	}
	var fields Object
	if builder == nil {
		fields = Object{}
	}
	for offset := reader.spaceEnd(raw, 1); raw[offset] != '}'; {
		end := reader.stringEnd(raw, offset)
		key := raw[offset+1 : end-1]
		if strings.Contains(key, `\`) || !utf8.ValidString(key) {
			var err error
			reader.opaque(end - offset)
			key, err = decodeObjectKey(raw[offset:end])
			if err != nil {
				return nil, err
			}
		} else if builder == nil {
			key = strings.Clone(key)
			if reader != nil && key != "" {
			}
		}
		offset = reader.spaceEnd(raw, reader.spaceEnd(raw, end)+1)
		end = reader.valueEnd(raw, offset)
		// Retained metadata must not keep a large frame alive through a tiny field.
		member := Value{raw: reader.fragment(raw[offset:end])}
		if builder == nil {
			fields[key] = member
		} else {
			builder.addField(objectField{key: key, value: member})
		}
		offset = reader.spaceEnd(raw, end)
		if raw[offset] == ',' {
			offset = reader.spaceEnd(raw, offset+1)
		}
	}
	return fields, nil
}

type objectField struct {
	key   string
	value Value
}

func decodeObjectKey(raw string) (string, error) {
	var key string
	err := sonic.ConfigStd.UnmarshalFromString(raw, &key)
	return key, err
}

func (value Value) readArray() ([]Value, error) {
	return value.readArrayWithin(nil)
}

func (value Value) readArrayWithin(reader *valueReader) ([]Value, error) {
	raw := strings.TrimSpace(value.raw)
	if raw == "null" {
		return nil, nil
	}
	if len(raw) == 0 || raw[0] != '[' {
		return nil, fmt.Errorf("expected JSON array")
	}
	items := []Value{}
	for offset := reader.spaceEnd(raw, 1); raw[offset] != ']'; {
		end := reader.valueEnd(raw, offset)
		items = append(items, Value{raw: reader.fragment(raw[offset:end])})
		offset = reader.spaceEnd(raw, end)
		if raw[offset] == ',' {
			offset = reader.spaceEnd(raw, offset+1)
		}
	}
	return items, nil
}

func skipJSONSpace(raw string, offset int) int { return wire.SkipSpace(raw, offset) }

// These span scanners operate only on Value's validated JSON, never raw input.
func jsonStringEnd(raw string, start int) int { return wire.StringEnd(raw, start) }

func jsonValueEnd(raw string, start int) int { return wire.ValueEnd(raw, start) }

// --- value_encode.go ---

func encodeValueContainer(value any) (Value, bool) {
	var keyStorage, partStorage [16]string
	keys := keyStorage[:0]
	var object Object
	var items []Value
	var isObject bool
	switch container := value.(type) {
	case Object:
		if container == nil {
			return Value{raw: "null"}, true
		}
		if len(container) == 0 {
			return Value{raw: "{}"}, true
		}
		if len(container) == 1 {
			for key, item := range container {
				if item.IsZero() {
					return Value{}, false
				}
				if jsonStringBytes(key) == len(key)+2 {
					part := compactValueString(item.raw)
					return Value{raw: `{"` + key + `":` + part + `}`}, true
				}
			}
		}
		isObject = true
		object = container
		if len(container) > len(keyStorage) {
			keys = make([]string, 0, len(container))
		}
		for key := range container {
			keys = append(keys, key)
		}
		if len(keys) > 1 {
			slices.Sort(keys)
		}
	case []Value:
		if container == nil {
			return Value{raw: "null"}, true
		}
		if len(container) == 0 {
			return Value{raw: "[]"}, true
		}
		items = container
	default:
		return Value{}, false
	}
	for _, item := range items {
		if item.IsZero() {
			// Select the old encoder before writing anything so its exact error
			// type and first offending element remain unchanged.
			return Value{}, false
		}
	}
	for _, item := range object {
		if item.IsZero() {
			return Value{}, false
		}
	}
	count := len(items)
	if isObject {
		count = len(keys)
	}
	parts := partStorage[:min(count, len(partStorage))]
	if count > len(partStorage) {
		parts = make([]string, count)
	}
	length := 2
	add := func(count int) bool {
		if count > int(^uint(0)>>1)-length {
			return false
		}
		length += count
		return true
	}
	for index := range count {
		var item Value
		if isObject {
			item = object[keys[index]]
		} else {
			item = items[index]
		}
		parts[index] = compactValueString(item.raw)
		if !add(len(parts[index])) || index > 0 && !add(1) {
			return Value{}, false
		}
		if isObject {
			if !add(jsonStringBytes(keys[index])) || !add(1) {
				return Value{}, false
			}
		}
	}
	var output strings.Builder
	output.Grow(length)
	if isObject {
		output.WriteByte('{')
	} else {
		output.WriteByte('[')
	}
	for index, part := range parts {
		if index > 0 {
			output.WriteByte(',')
		}
		if isObject {
			key := keys[index]
			if jsonStringBytes(key) == len(key)+2 {
				output.WriteByte('"')
				output.WriteString(key)
				output.WriteByte('"')
			} else {
				encoded, _ := sonic.ConfigStd.MarshalToString(key)
				output.WriteString(encoded)
			}
			output.WriteByte(':')
		}
		output.WriteString(part)
	}
	if isObject {
		output.WriteByte('}')
	} else {
		output.WriteByte(']')
	}
	return Value{raw: output.String()}, true
}

// Validated JSON needs only whitespace compaction and the codec's HTML /
// line separator escapes. The common base64 path returns its immutable string.
func compactValueString(raw string) string {
	return compactObservedWireString(raw, nil, EngineRegion{})
}

func compactObservedWireString(raw string, trace *MaterializationTrace, region EngineRegion) string {
	result, _ := normalizeWireString(raw, trace, region)
	return result
}

func normalizeWireString(raw string, trace *MaterializationTrace, region EngineRegion) (string, bool) {
	result, stable, _ := normalizeWireStringWithKind(raw, trace, region)
	return result, stable
}

func normalizeWireStringWithKind(raw string, trace *MaterializationTrace, region EngineRegion) (string, bool, bool) {
	if compact, proven, singleString := compactObservedWireSpanKind(raw, trace, region); proven {
		return compact, true, singleString
	}
	encoded, _ := sonic.ConfigStd.MarshalToString(Value{raw: raw})
	result := ownEncodedString(encoded)
	if trace != nil {
		if spanIdentity(result) != spanIdentity(encoded) {
		}
	}
	return result, false, false
}

func compactObservedWireSpan(raw string, trace *MaterializationTrace, region EngineRegion) (string, bool) {
	compact, proven, _ := compactObservedWireSpanKind(raw, trace, region)
	return compact, proven
}

func compactObservedWireSpanKind(raw string, trace *MaterializationTrace, region EngineRegion) (string, bool, bool) {
	firstSpace := len(raw)
	visited := 0
	singleString := false
	for offset := 0; offset < len(raw); offset++ {
		visited++
		switch raw[offset] {
		case ' ', '\t', '\r', '\n':
			firstSpace = min(firstSpace, offset)
		case '"':
			var end int
			var unchanged bool
			if trace == nil {
				end, unchanged = scanJSONStringUnchanged(raw, offset)
			} else {
				end = jsonStringEnd(raw, offset)
				unchanged = wireSpanStringUnchanged(raw[offset:end])
			}
			if !unchanged {
				if trace != nil {
				}
				return "", false, false
			}
			if offset == 0 && end == len(raw) {
				singleString = true
			}
			offset = end - 1
		}
	}
	if trace != nil {
	}
	if firstSpace == len(raw) {
		return raw, true, singleString
	}
	var output strings.Builder
	output.Grow(len(raw))
	start := 0
	visited = 0
	for offset := firstSpace; offset < len(raw); offset++ {
		visited++
		switch raw[offset] {
		case ' ', '\t', '\r', '\n':
			output.WriteString(raw[start:offset])
			start = skipJSONSpace(raw, offset)
			offset = start - 1
		case '"':
			offset = jsonStringEnd(raw, offset) - 1
		}
	}
	output.WriteString(raw[start:])
	if trace != nil {
	}
	return output.String(), true, false
}

// --- value_fixed.go ---

func fixedStringValue(text string) (Value, bool) {
	switch text {
	case "":
		return Value{raw: `""`}, true
	case "message":
		return Value{raw: `"message"`}, true
	case "text":
		return Value{raw: `"text"`}, true
	case "image":
		return Value{raw: `"image"`}, true
	case "audio":
		return Value{raw: `"audio"`}, true
	case "video":
		return Value{raw: `"video"`}, true
	case "document":
		return Value{raw: `"document"`}, true
	case "reasoning":
		return Value{raw: `"reasoning"`}, true
	case "refusal":
		return Value{raw: `"refusal"`}, true
	case "tool_call":
		return Value{raw: `"tool_call"`}, true
	case "tool_result":
		return Value{raw: `"tool_result"`}, true
	case "server_tool":
		return Value{raw: `"server_tool"`}, true
	case "opaque":
		return Value{raw: `"opaque"`}, true
	case "summary":
		return Value{raw: `"summary"`}, true
	case "structured":
		return Value{raw: `"structured"`}, true
	case "json":
		return Value{raw: `"json"`}, true
	case "function":
		return Value{raw: `"function"`}, true
	case "free_text":
		return Value{raw: `"free_text"`}, true
	case "server":
		return Value{raw: `"server"`}, true
	case "user":
		return Value{raw: `"user"`}, true
	case "assistant":
		return Value{raw: `"assistant"`}, true
	case "system":
		return Value{raw: `"system"`}, true
	case "developer":
		return Value{raw: `"developer"`}, true
	case "tool":
		return Value{raw: `"tool"`}, true
	case "none":
		return Value{raw: `"none"`}, true
	case "auto":
		return Value{raw: `"auto"`}, true
	case "required":
		return Value{raw: `"required"`}, true
	case "enabled":
		return Value{raw: `"enabled"`}, true
	case "disabled":
		return Value{raw: `"disabled"`}, true
	case "between_tools":
		return Value{raw: `"between_tools"`}, true
	case "all":
		return Value{raw: `"all"`}, true
	case "minimal":
		return Value{raw: `"minimal"`}, true
	case "low":
		return Value{raw: `"low"`}, true
	case "medium":
		return Value{raw: `"medium"`}, true
	case "high":
		return Value{raw: `"high"`}, true
	case "xhigh":
		return Value{raw: `"xhigh"`}, true
	case "max":
		return Value{raw: `"max"`}, true
	case "generation":
		return Value{raw: `"generation"`}, true
	case "explicit":
		return Value{raw: `"explicit"`}, true
	case "implicit":
		return Value{raw: `"implicit"`}, true
	case "breakpoint":
		return Value{raw: `"breakpoint"`}, true
	case "key":
		return Value{raw: `"key"`}, true
	case "retention":
		return Value{raw: `"retention"`}, true
	case "resource":
		return Value{raw: `"resource"`}, true
	case "mode":
		return Value{raw: `"mode"`}, true
	case "options.ttl":
		return Value{raw: `"options.ttl"`}, true
	case "prewarm":
		return Value{raw: `"prewarm"`}, true
	case "content":
		return Value{raw: `"content"`}, true
	case "response":
		return Value{raw: `"response"`}, true
	case "usage":
		return Value{raw: `"usage"`}, true
	case "visible-text":
		return Value{raw: `"visible-text"`}, true
	case "state":
		return Value{raw: `"state"`}, true
	case "information":
		return Value{raw: `"information"`}, true
	case "true":
		return Value{raw: `"true"`}, true
	case "false":
		return Value{raw: `"false"`}, true
	case "automatic":
		return Value{raw: `"automatic"`}, true
	case "object":
		return Value{raw: `"object"`}, true
	case "array":
		return Value{raw: `"array"`}, true
	case "string":
		return Value{raw: `"string"`}, true
	case "number":
		return Value{raw: `"number"`}, true
	case "boolean":
		return Value{raw: `"boolean"`}, true
	case "null":
		return Value{raw: `"null"`}, true
	case "missing":
		return Value{raw: `"missing"`}, true
	case "decode_request":
		return Value{raw: `"decode_request"`}, true
	case "encode_request":
		return Value{raw: `"encode_request"`}, true
	case "decode_response":
		return Value{raw: `"decode_response"`}, true
	case "encode_response":
		return Value{raw: `"encode_response"`}, true
	case "decode_event":
		return Value{raw: `"decode_event"`}, true
	case "encode_event":
		return Value{raw: `"encode_event"`}, true
	case "decode_upstream_event":
		return Value{raw: `"decode_upstream_event"`}, true
	case "encode_upstream_event":
		return Value{raw: `"encode_upstream_event"`}, true
	case "observed":
		return Value{raw: `"observed"`}, true
	case "declared":
		return Value{raw: `"declared"`}, true
	case "derived":
		return Value{raw: `"derived"`}, true
	case "estimated":
		return Value{raw: `"estimated"`}, true
	case "provider":
		return Value{raw: `"provider"`}, true
	case "client":
		return Value{raw: `"client"`}, true
	case "gateway":
		return Value{raw: `"gateway"`}, true
	case "model":
		return Value{raw: `"model"`}, true
	case "wire":
		return Value{raw: `"wire"`}, true
	case "input":
		return Value{raw: `"input"`}, true
	case "output":
		return Value{raw: `"output"`}, true
	case "total":
		return Value{raw: `"total"`}, true
	case "cached":
		return Value{raw: `"cached"`}, true
	case "completed":
		return Value{raw: `"completed"`}, true
	case "incomplete":
		return Value{raw: `"incomplete"`}, true
	case "failed":
		return Value{raw: `"failed"`}, true
	case "cancelled":
		return Value{raw: `"cancelled"`}, true
	case "in_progress":
		return Value{raw: `"in_progress"`}, true
	case "stop":
		return Value{raw: `"stop"`}, true
	case "end_turn":
		return Value{raw: `"end_turn"`}, true
	case "length":
		return Value{raw: `"length"`}, true
	case "tool_calls":
		return Value{raw: `"tool_calls"`}, true
	case "max_tokens":
		return Value{raw: `"max_tokens"`}, true
	case "http_json":
		return Value{raw: `"http_json"`}, true
	case "sse":
		return Value{raw: `"sse"`}, true
	case "websocket":
		return Value{raw: `"websocket"`}, true
	case "generate":
		return Value{raw: `"generate"`}, true
	case "count_tokens":
		return Value{raw: `"count_tokens"`}, true
	case "openai-responses":
		return Value{raw: `"openai-responses"`}, true
	case "openai-chat-completions":
		return Value{raw: `"openai-chat-completions"`}, true
	case "anthropic-messages":
		return Value{raw: `"anthropic-messages"`}, true
	case "google-generate-content":
		return Value{raw: `"google-generate-content"`}, true
	case "default":
		return Value{raw: `"default"`}, true
	case "exact":
		return Value{raw: `"exact"`}, true
	case "degrade":
		return Value{raw: `"degrade"`}, true
	case "drop":
		return Value{raw: `"drop"`}, true
	case "reject":
		return Value{raw: `"reject"`}, true
	case "keep":
		return Value{raw: `"keep"`}, true
	case "preserve":
		return Value{raw: `"preserve"`}, true
	case "canonical":
		return Value{raw: `"canonical"`}, true
	default:
		return Value{}, false
	}
}

// --- value_hash.go ---

const valueHashChunkBytes = 32 << 10

// Hash the exact stored bytes. Compaction would change provenance and revision
// identities; large values need only a bounded scratch buffer, not a full copy.
func hashValue(value Value) string {
	var sum [sha256.Size]byte
	if value.Len() <= valueHashChunkBytes {
		sum = sha256.Sum256(value.Bytes())
	} else {
		sum = hashValueChunks(value.raw)
	}
	return hex.EncodeToString(sum[:])
}

func hashValueChunks(raw string) [sha256.Size]byte {
	return hashValueParts(raw)
}

func packageArchiveHash(packageValue Value, compilerVersion string) string {
	result := hashValueParts(`{"compilerVersion":`, StringValue(compilerVersion).raw, `,"package":`, packageValue.raw, "}")
	return hex.EncodeToString(result[:])
}

func hashValueParts(parts ...string) [sha256.Size]byte {
	hash := sha256.New()
	var buffer [valueHashChunkBytes]byte
	for _, raw := range parts {
		for len(raw) != 0 {
			count := copy(buffer[:], raw)
			_, _ = hash.Write(buffer[:count])
			raw = raw[count:]
		}
	}
	var sum [sha256.Size]byte
	hash.Sum(sum[:0])
	return sum
}

// --- value_identity.go ---

type immutableSpan struct {
	data  *byte
	bytes int
}

func spanIdentity(raw string) immutableSpan {
	return immutableSpan{unsafe.StringData(raw), len(raw)}
}

// --- value_index.go ---

const valueIndexEntries = 4096

type valueIndex struct {
	root         string
	minimumBytes int
	once         sync.Once
	ends         map[*byte]int
}

func (reader *valueReader) valueEnd(raw string, start int) int {
	if reader != nil && reader.index != nil && len(raw) >= reader.minimumSharedBytes {
		index := reader.index
		index.once.Do(func() { index.indexLargeSpansObserved(reader.trace, reader.region) })
		if length := index.ends[spanIdentity(raw[start:]).data]; length != 0 && length <= len(raw)-start {
			return start + length
		}
	}
	if reader == nil {
		return jsonValueEnd(raw, start)
	}
	return jsonValueEnd(raw, start)
}

func (index *valueIndex) indexLargeSpansObserved(_ *MaterializationTrace, _ EngineRegion) {
	raw := index.root
	var stack [typedMeterTraversalDepth]int
	depth := 0
	ends := make(map[*byte]int)
	add := func(start, end int) bool {
		if end-start < index.minimumBytes {
			return true
		}
		if len(ends) >= valueIndexEntries {
			return false
		}
		ends[spanIdentity(raw[start:end]).data] = end - start
		return true
	}
	for offset := 0; offset < len(raw); {
		switch raw[offset] {
		case '"':
			end := jsonStringEnd(raw, offset)
			if !add(offset, end) {
				return
			}
			offset = end
		case '{', '[':
			if depth == len(stack) {
				return
			}
			stack[depth] = offset
			depth++
			offset++
		case '}', ']':
			depth--
			offset++
			if !add(stack[depth], offset) {
				return
			}
		default:
			offset++
		}
	}
	index.ends = ends
}

// --- value_pointer.go ---

func readValuePointer(value Value, pointer []string) (Value, error) {
	return readValuePointerWithin(value, pointer, nil)
}

func readValuePointerWithin(value Value, pointer []string, reader *valueReader) (Value, error) {
	return readValuePointerWithObjectReader(value, pointer, reader, nil)
}

func readValuePointerWithObjectReader(value Value, pointer []string, reader *valueReader, objects *planObjectReader) (Value, error) {
	if len(pointer) == 0 {
		return value, nil
	}
	var owner *planObjectReader
	for _, key := range pointer {
		if value.IsZero() {
			return Value{}, nil
		}
		if value.IsObject() {
			if enclosing := objects.ownerFor(value); enclosing != nil {
				owner = enclosing
			}
			next, err := owner.readOwnedMemberObserved(value, key, reader)
			if err != nil {
				return Value{}, err
			}
			value = next
			continue
		}
		if !value.IsArray() {
			return Value{}, fmt.Errorf("JSON pointer traverses a scalar")
		}
		index, err := strconv.Atoi(key)
		if err != nil || index < 0 || strconv.Itoa(index) != key {
			return Value{}, fmt.Errorf("invalid array index in JSON pointer")
		}
		value = scanArrayMember(value, index, reader)
	}
	return Value{raw: reader.fragment(value.raw)}, nil
}

func scanArrayMember(value Value, index int, reader *valueReader) Value {
	raw := strings.TrimSpace(value.raw)
	for offset := reader.spaceEnd(raw, 1); raw[offset] != ']'; index-- {
		end := reader.valueEnd(raw, offset)
		if index == 0 {
			return Value{raw: raw[offset:end]}
		}
		offset = reader.spaceEnd(raw, end)
		if raw[offset] == ',' {
			offset = reader.spaceEnd(raw, offset+1)
		}
	}
	return Value{}
}

// Single reads of small, already validated objects do not need a parse tree.
// Keep the last matching key, including escaped and invalid Unicode spellings.
func scanObjectMember(value Value, key string) (Value, error) {
	return scanObjectMemberObserved(value, key, nil)
}

func scanObjectMemberObserved(value Value, key string, reader *valueReader) (Value, error) {
	raw := strings.TrimSpace(value.raw)
	var selected Value
	for offset := reader.spaceEnd(raw, 1); raw[offset] != '}'; {
		end := reader.stringEnd(raw, offset)
		name := raw[offset+1 : end-1]
		if strings.Contains(name, `\`) || !utf8.ValidString(name) {
			var err error
			reader.opaque(end - offset)
			name, err = decodeObjectKey(raw[offset:end])
			if err != nil {
				return Value{}, err
			}
		}
		offset = reader.spaceEnd(raw, reader.spaceEnd(raw, end)+1)
		end = reader.valueEnd(raw, offset)
		if name == key {
			selected = Value{raw: raw[offset:end]}
		}
		offset = reader.spaceEnd(raw, end)
		if raw[offset] == ',' {
			offset = reader.spaceEnd(raw, offset+1)
		}
	}
	return selected, nil
}

// --- value_reader.go ---

const requestViewMinBytes = 64 << 10

// valueReader is scoped to one decode. Small fragments are detached immediately;
// sharing is useful only for payloads that account for a substantial part of the
// root. Public ReadObject/Decode continue to return independent child storage.
type valueReader struct {
	minimumSharedBytes     int
	index                  *valueIndex
	requireCapturedOrigins bool
	canGrowThreshold       bool
	isBorrowed             bool
	detachFragments        bool
	trace                  *MaterializationTrace
	region                 EngineRegion
	ownedUsage             **usageValueSpans
	usageTrace             *MaterializationTrace
	usageRegion            EngineRegion
}

func minimumSharedValueBytes(parentBytes int) int {
	return max(requestViewMinBytes, parentBytes/4)
}

// Constructed raw containers can exceed the original input's largest Value.
// An encoder's private reader retains the largest threshold across bindings;
// borrowed decoder readers receive only a local adjustment.
func (reader *valueReader) forParent(value Value) *valueReader {
	if reader == nil || reader.isBorrowed {
		return reader
	}
	minimum := minimumSharedValueBytes(value.Len())
	if minimum <= reader.minimumSharedBytes {
		return reader
	}
	if reader.canGrowThreshold {
		reader.minimumSharedBytes = minimum
		return reader
	}
	parent := *reader
	parent.minimumSharedBytes = minimum
	return &parent
}

func requestValueReader(root Value) *valueReader {
	reader := &valueReader{minimumSharedBytes: minimumSharedValueBytes(root.Len())}
	if len(root.raw) >= requestViewMinBytes {
		reader.index = &valueIndex{root: root.raw, minimumBytes: reader.minimumSharedBytes}
	}
	return reader
}

// WithValueReader scopes large immutable views to a trusted adapter invocation.
// Containers are always caller-owned and small values are detached. Do not keep
// this context or large views beyond the invocation unless they intentionally
// own the payload; detach any values saved as long-lived resource identifiers.
// The public Value.ReadObject and Value.Decode ownership contracts are unchanged.
func (options EvaluationContext) WithValueReader(root Value) EvaluationContext {
	options.valueReader = requestValueReader(root)
	return options
}

func (reader *valueReader) fragment(raw string) string {
	if reader != nil && !reader.detachFragments && (reader.isBorrowed || len(raw) >= reader.minimumSharedBytes) {
		return raw
	}
	owned := strings.Clone(raw)
	if reader != nil && len(owned) != 0 {
	}
	return owned
}

func (reader *valueReader) stringEnd(raw string, start int) int {
	if reader == nil {
		return jsonStringEnd(raw, start)
	}
	return jsonStringEnd(raw, start)
}

func (reader *valueReader) spaceEnd(raw string, start int) int {
	if reader == nil {
		return skipJSONSpace(raw, start)
	}
	return skipJSONSpace(raw, start)
}

func (reader *valueReader) opaque(bytes int) {
	if reader != nil {
	}
}

// ReadObject lets trusted adapters borrow large immutable request fragments.
// Outside a request decode it retains Value.ReadObject's ownership behavior.
func (options EvaluationContext) ReadObject(value Value) (Object, error) {
	return value.readObjectWithin(options.valueReader)
}

// ReadArray preserves the builtin adapter's absent/null distinction while
// allowing the same request-owned views as ReadObject.
func (options EvaluationContext) ReadArray(value Value) ([]Value, error) {
	return value.readArrayWithin(options.valueReader)
}

// Resource IDs can survive in continuation storage. Even a large signature
// must own its bytes instead of pinning the original request behind a slice.
func detachRequestResources(request *Request) {
	detachResourceIDs(request.Resources)
	detachCacheValues(request.Cache)
	detachNodeResources(request.Content)
	for index := range request.Tools {
		detachCacheValues(request.Tools[index].Cache)
	}
}

func detachEventResources(event *Event) {
	if event.Request != nil {
		detachRequestResources(event.Request)
	}
	if event.Item != nil {
		detachNodeResource(event.Item)
	}
	if event.Response != nil {
		detachNodeResources(event.Response.Content)
	}
	if event.Media != nil {
		event.Media.Reference.ID.raw = strings.Clone(event.Media.Reference.ID.raw)
	}
}

func detachResourceIDs(resources []Resource) {
	for index := range resources {
		resources[index].ID.raw = strings.Clone(resources[index].ID.raw)
	}
}

func detachCacheValues(intents []CacheIntent) {
	for index := range intents {
		intent := &intents[index]
		intent.Value.raw = strings.Clone(intent.Value.raw)
		intent.TTL.raw = strings.Clone(intent.TTL.raw)
		if intent.Resource != nil {
			intent.Resource.ID.raw = strings.Clone(intent.Resource.ID.raw)
		}
	}
}

func detachNodeResources(nodes []Node) {
	for index := range nodes {
		detachNodeResource(&nodes[index])
	}
}

func detachNodeResource(node *Node) {
	detachResourceIDs(node.Resources)
	detachCacheValues(node.Cache)
	detachNodeResources(node.Children)
	detachNodeResources(node.ReasoningContent)
}

// --- value_scalar.go ---

func decodeScalarValue(raw string, target any) bool {
	text := strings.Trim(raw, " \t\r\n")
	switch output := target.(type) {
	case *string:
		if output == nil {
			return false
		}
		if text == "null" {
			return true
		}
		if len(text) < 2 || text[0] != '"' || text[len(text)-1] != '"' {
			return false
		}
		body := text[1 : len(text)-1]
		for index := range len(body) {
			character := body[index]
			// Escapes and Unicode retain the decoder's surrogate/invalid-byte
			// policies. ASCII covers the short semantic enums and role names.
			if character < 0x20 || character >= 0x80 || character == '\\' || character == '"' {
				return false
			}
		}
		*output = strings.Clone(body)
		return true
	case *bool:
		if output == nil {
			return false
		}
		switch text {
		case "null":
			return true
		case "true":
			*output = true
			return true
		case "false":
			*output = false
			return true
		}
	case *int:
		if output == nil {
			return false
		}
		if text == "null" {
			return true
		}
		if isJSONInteger(text) {
			if number, err := strconv.ParseInt(text, 10, strconv.IntSize); err == nil {
				*output = int(number)
				return true
			}
		}
	case *int64:
		if output == nil {
			return false
		}
		if text == "null" {
			return true
		}
		if isJSONInteger(text) {
			if number, err := strconv.ParseInt(text, 10, 64); err == nil {
				*output = number
				return true
			}
		}
	case *uint64:
		if output == nil {
			return false
		}
		if text == "null" {
			return true
		}
		if isJSONInteger(text) && text[0] != '-' {
			if number, err := strconv.ParseUint(text, 10, 64); err == nil {
				*output = number
				return true
			}
		}
	}
	return false
}

func isJSONInteger(text string) bool {
	if text == "" {
		return false
	}
	if text[0] == '-' {
		text = text[1:]
	}
	if text == "" || len(text) > 1 && text[0] == '0' {
		return false
	}
	for index := range len(text) {
		if text[index] < '0' || text[index] > '9' {
			return false
		}
	}
	return true
}

// --- value_schema.go ---

const maxNumericConversionDigits = 4096

// Native numbers remain unrestricted JSON lexemes. Numeric operations impose
// a finite decimal bound so a short exponent cannot request gigabytes of math.
func exactNumber(text string) (*big.Rat, bool) {
	if len(text) > maxNumericConversionDigits {
		return nil, false
	}
	if index := strings.IndexAny(text, "eE"); index >= 0 {
		exponent, err := strconv.Atoi(text[index+1:])
		if err != nil || exponent > maxNumericConversionDigits || exponent < -maxNumericConversionDigits {
			return nil, false
		}
	}
	return new(big.Rat).SetString(text)
}

func valueType(value Value) JSONType {
	if value.IsZero() {
		return AnyType
	}
	raw := strings.TrimSpace(value.raw)
	switch raw[0] {
	case 'n':
		return NullType
	case '"':
		return StringType
	case 't', 'f':
		return BooleanType
	case '[':
		return ArrayType
	case '{':
		return ObjectType
	default:
		number, ok := exactNumber(raw)
		if ok && number.IsInt() {
			return IntegerType
		}
		return NumberType
	}
}

// Value already contains valid JSON. Classifying its token must not expand a
// number or materialize a container just to distinguish JSON kinds.
func jsonValueKind(value Value) string {
	if value.IsZero() {
		return "missing"
	}
	switch strings.TrimSpace(value.raw)[0] {
	case 'n':
		return "null"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case '[':
		return "array"
	case '{':
		return "object"
	default:
		return "number"
	}
}

func isAssignable(actual, expected JSONType) bool {
	return actual == AnyType || expected == AnyType || actual == expected || (actual == IntegerType && expected == NumberType)
}

func isJSONType(kind JSONType) bool {
	switch kind {
	case AnyType, ObjectType, ArrayType, StringType, NumberType, IntegerType, BooleanType, NullType:
		return true
	}
	return false
}

func validateSchema(schema *ValueSchema, path string, depth int, limits Limits) error {
	if schema == nil {
		return nil
	}
	if depth > limits.Depth {
		return fmt.Errorf("%s exceeds schema depth limit", path)
	}
	if !isJSONType(schema.Type) {
		return fmt.Errorf("%s has unsupported type %q", path, schema.Type)
	}
	if schema.Type != ObjectType && (len(schema.Properties) > 0 || len(schema.Required) > 0 || schema.AllowUnknown) {
		return fmt.Errorf("%s declares object rules for a non-object", path)
	}
	if schema.Type != ArrayType && schema.Items != nil {
		return fmt.Errorf("%s declares items for a non-array", path)
	}
	seen := make(map[string]bool)
	for _, key := range schema.Required {
		if _, ok := schema.Properties[key]; !ok || seen[key] {
			return fmt.Errorf("%s required key %q is unknown or duplicate", path, key)
		}
		seen[key] = true
	}
	for _, key := range sortedKeys(schema.Properties) {
		child := schema.Properties[key]
		if err := validateSchema(&child, path+"/properties/"+key, depth+1, limits); err != nil {
			return err
		}
	}
	if err := validateSchema(schema.Items, path+"/items", depth+1, limits); err != nil {
		return err
	}
	for _, value := range schema.Enum {
		if !isAssignable(valueType(value), schema.Type) {
			return fmt.Errorf("%s enum contains an incompatible value", path)
		}
	}
	return nil
}

func sortedKeys[K ~string, V any](object map[K]V) []K {
	keys := make([]K, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// equalValues compares two values by their decoded JSON content, not their raw
// bytes. Two spellings of the same value (`1` vs `1.0`, reordered keys) must
// compare equal, because a caller that re-encodes a semantically unchanged node
// would otherwise look like an edit and force native reconciliation to treat an
// unmapped field as changed. equalJSON applies exact numeric comparison for
// that reason; a byte comparison would be both stricter and wrong.
func equalValues(left, right Value) bool {
	if left.raw == right.raw {
		return true
	}
	leftKind, rightKind := jsonValueKind(left), jsonValueKind(right)
	if leftKind != rightKind {
		return false
	}
	switch leftKind {
	case "string":
		first, firstErr := readComparisonString(left)
		second, secondErr := readComparisonString(right)
		return firstErr == nil && secondErr == nil && first == second
	case "null":
		return true
	case "boolean":
		return strings.TrimSpace(left.raw) == strings.TrimSpace(right.raw)
	case "number":
		first, isValid := exactNumber(strings.TrimSpace(left.raw))
		if !isValid {
			return false
		}
		second, isValid := exactNumber(strings.TrimSpace(right.raw))
		return isValid && first.Cmp(second) == 0
	}
	var leftDecoded, rightDecoded any
	if left.Decode(&leftDecoded) != nil || right.Decode(&rightDecoded) != nil {
		return false
	}
	return equalJSON(leftDecoded, rightDecoded)
}

func equalJSON(left, right any) bool {
	switch a := left.(type) {
	case json.Number:
		b, ok := right.(json.Number)
		if !ok {
			return false
		}
		x, ok := exactNumber(a.String())
		if !ok {
			return false
		}
		y, ok := exactNumber(b.String())
		return ok && x.Cmp(y) == 0
	case map[string]any:
		b, ok := right.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for key, value := range a {
			other, exists := b[key]
			if !exists || !equalJSON(value, other) {
				return false
			}
		}
		return true
	case []any:
		b, ok := right.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for index, value := range a {
			if !equalJSON(value, b[index]) {
				return false
			}
		}
		return true
	default:
		return left == right
	}
}
