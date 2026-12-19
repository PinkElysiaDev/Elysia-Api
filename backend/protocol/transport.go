package protocol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/internal/eventstream"
	sse "github.com/tmaxmax/go-sse"
)

// --- http_failure.go ---

func (compiled *Compiled) DecodeHTTPFailure(ctx context.Context, status int, body []byte, options EvaluationContext) (*Response, error) {
	if status >= 200 && status < 300 {
		return nil, fmt.Errorf("HTTP failure decoding requires a non-success status")
	}
	values := Object{}
	for name, value := range options.Values {
		values[name] = value
	}
	statusValue, err := EncodeValue(status)
	if err != nil {
		return nil, err
	}
	values["httpStatus"] = statusValue
	options.Values = values
	response, err := compiled.DecodeResponse(ctx, body, options)
	if err != nil {
		return nil, err
	}
	if CheckGenerationOutcome(response) == nil {
		return nil, compiled.missingHTTPFailure()
	}
	return response, nil
}

func (compiled *Compiled) missingHTTPFailure() error {
	return compiled.runtimeError(DecodeResponse, IssuesError([]ConversionIssue{{
		Code: UpstreamContractViolation, Severity: SeverityError, Direction: DecodeResponse, Stage: "decode.response", Path: "/error",
		Reason:     "non-success HTTP body did not decode to a declared generation failure",
		Suggestion: "Correct the upstream HTTP error body or the declared response failure mapping.",
	}}))
}

// --- transport_body_size.go ---

func ReadBoundedBodyText(reader io.Reader, limit int, size int64) (string, error) {
	body, err := ReadBoundedBodyWithSize(reader, limit, size)
	if err != nil {
		return "", err
	}
	return unsafe.String(unsafe.SliceData(body), len(body)), nil
}

// ReadBoundedBodyWithSize treats size only as an allocation hint, never a limit
// or proof of the body's actual length. Large and unknown sizes keep the chunked
// reader, avoiding eager allocations near the configured request limit.
func ReadBoundedBodyWithSize(reader io.Reader, limit int, size int64) ([]byte, error) {
	if size <= 0 || size > min(int64(limit), 8<<20) {
		return ReadBoundedBody(reader, limit)
	}
	return readBoundedBody(reader, limit, int(size))
}

// One spare byte lets an accurately sized body reach EOF without reallocating,
// while still detecting a dishonest length. The caller always bounds the reader.
func readBodyWithSize(reader io.Reader, size int) ([]byte, error) {
	if size == 0 {
		return io.ReadAll(reader)
	}
	body := make([]byte, 0, size+1)
	for len(body) < cap(body) {
		n, err := reader.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return body, err
		}
	}
	// A hint can be wrong. Preserve the original read-to-limit behavior and
	// error semantics rather than truncating or trusting the advertised length.
	tail, err := io.ReadAll(reader)
	return append(body, tail...), err
}

// --- transport_http.go ---

const DefaultStreamIdleMillis = 600000

// MaxStreamIdleMillis bounds explicit overrides independently of the default.
const MaxStreamIdleMillis = 3600000

// BuildHTTPRequest constructs the declared operation. The caller owns the
// configured HTTP client, outbound address policy, proxy and TLS settings.
func BuildHTTPRequest(ctx context.Context, baseURL, credential string, operation Operation, body []byte, parameters map[string]string) (*http.Request, error) {
	return buildHTTPRequest(ctx, baseURL, credential, operation, bytes.NewReader(body), parameters)
}

// BuildHTTPRequestText uses immutable storage for the body and GetBody.
func BuildHTTPRequestText(ctx context.Context, baseURL, credential string, operation Operation, body string, parameters map[string]string) (*http.Request, error) {
	return buildHTTPRequest(ctx, baseURL, credential, operation, strings.NewReader(body), parameters)
}

// ResolveTargetURL resolves baseURL + operation.Path into a validated HTTP(S) target URL.
// When baseURL ends with "/", operation.Path is not appended and the marker trailing slash
// is stripped (except for the root path "/").
func ResolveTargetURL(baseURL string, operation Operation, parameters map[string]string) (*url.URL, error) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return nil, fmt.Errorf("invalid protocol target URL")
	}
	var rawTarget string
	if strings.HasSuffix(trimmed, "/") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid protocol target URL")
		}
		if parsed.Path != "" && parsed.Path != "/" {
			parsed.Path = strings.TrimRight(parsed.Path, "/")
			if parsed.RawPath != "" {
				parsed.RawPath = strings.TrimRight(parsed.RawPath, "/")
			}
		}
		rawTarget = parsed.String()
	} else {
		path, err := ExpandOperationPath(operation.Path, parameters)
		if err != nil {
			return nil, err
		}
		rawTarget = trimmed + path
	}
	target, err := url.Parse(rawTarget)
	if err != nil {
		return nil, fmt.Errorf("invalid protocol target URL")
	}
	if target.Scheme != "http" && target.Scheme != "https" {
		return nil, fmt.Errorf("protocol target requires HTTP or HTTPS")
	}
	if target.User != nil || target.Host == "" {
		return nil, fmt.Errorf("protocol target requires a host without embedded credentials")
	}
	return target, nil
}

func buildHTTPRequest(ctx context.Context, baseURL, credential string, operation Operation, body io.Reader, parameters map[string]string) (*http.Request, error) {
	target, err := ResolveTargetURL(baseURL, operation, parameters)
	if err != nil {
		return nil, err
	}
	query := target.Query()
	for key, value := range operation.Query {
		query.Set(key, value)
	}
	if operation.Auth.Location == "query" {
		query.Set(operation.Auth.Name, operation.Auth.Prefix+credential)
	}
	target.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, operation.Method, target.String(), body)
	if err != nil {
		return nil, fmt.Errorf("cannot construct protocol HTTP request")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", TransportContentType(operation.Transport))
	for name, value := range operation.Headers {
		request.Header.Set(name, value)
	}
	if operation.Auth.Location == "header" {
		if strings.ContainsAny(credential, "\r\n") {
			return nil, fmt.Errorf("protocol credential contains a line break")
		}
		request.Header.Set(operation.Auth.Name, operation.Auth.Prefix+credential)
	}
	return request, nil
}

// ExpandOperationPath substitutes explicitly named, escaped path components.
func ExpandOperationPath(path string, parameters map[string]string) (string, error) {
	for name, value := range parameters {
		path = strings.ReplaceAll(path, "{"+name+"}", url.PathEscape(value))
	}
	if strings.ContainsAny(path, "{}") {
		return "", fmt.Errorf("operation path has an unresolved parameter")
	}
	parsed, err := url.Parse(path)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.Contains(path, "\\") || parsed.Fragment != "" {
		return "", fmt.Errorf("operation path must stay relative to the configured host")
	}
	return path, nil
}

// MatchOperationPath extracts declared components without changing the router.
func MatchOperationPath(template, path string) (map[string]string, bool) {
	parts, actual := strings.Split(template, "/"), strings.Split(path, "/")
	if len(parts) != len(actual) {
		return nil, false
	}
	parameters := map[string]string{}
	for index, part := range parts {
		start, end := strings.IndexByte(part, '{'), strings.IndexByte(part, '}')
		if start < 0 || end < start {
			if part != actual[index] {
				return nil, false
			}
			continue
		}
		prefix, suffix := part[:start], part[end+1:]
		value := actual[index]
		if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, suffix) || len(value) <= len(prefix)+len(suffix) {
			return nil, false
		}
		parameters[part[start+1:end]] = value[len(prefix) : len(value)-len(suffix)]
	}
	return parameters, true
}

// TransportContentType returns the explicit framing media type.
func TransportContentType(transport Transport) string {
	switch transport {
	case SSE:
		return "text/event-stream"
	case NDJSON:
		return "application/x-ndjson"
	default:
		return "application/json"
	}
}

// ReadBoundedBody applies the same byte limit to inbound and upstream JSON.
func ReadBoundedBody(reader io.Reader, limit int) ([]byte, error) {
	return readBoundedBody(reader, limit, 0)
}

func readBoundedBody(reader io.Reader, limit, size int) ([]byte, error) {
	body, err := readBodyWithSize(io.LimitReader(reader, int64(limit)+1), size)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, resourceFailure("wire", "bytes", int(tooLarge.Limit), int(tooLarge.Limit)+1)
		}
		return nil, err
	}
	if len(body) > limit {
		return nil, resourceFailure("wire", "bytes", limit, len(body))
	}
	return body, nil
}

// ReadFrames handles fragmented SSE/NDJSON and drains usage after semantic
// completion. A transport end marker ends framing, never fabricates success.
func ReadFrames(ctx context.Context, reader io.Reader, operation Operation, limit int, consume func(Value, Object) error) error {
	if operation.Transport != SSE && operation.Transport != NDJSON {
		return fmt.Errorf("operation is not an HTTP event stream")
	}
	var name, id string
	isDone := false
	emit := func(raw string) error {
		if operation.Framing != nil && slices.Contains(operation.Framing.Done, raw) {
			isDone = true
			return nil
		}
		value, err := ParseObservedValueText(ctx, DecodeEvent, raw)
		if err != nil {
			return fmt.Errorf("invalid upstream event JSON: %w", err)
		}
		return consume(value, Object{"eventName": StringValue(name), "eventId": StringValue(id)})
	}
	if operation.Transport == SSE {
		// Stop on an explicit transport marker, not on semantic completion: late
		// usage frames must still be consumed before that marker.
		done := errors.New("SSE transport done")
		err := eventstream.Read(ctx, reader, limit, func(event sse.Event) error {
			name, id = event.Type, event.LastEventID
			if err := emit(event.Data); err != nil {
				return err
			}
			if isDone {
				return done
			}
			return nil
		})
		if errors.Is(err, done) {
			return nil
		}
		if errors.Is(err, bufio.ErrTooLong) {
			return resourceFailure("response_frame", "bytes", limit, limit+1)
		}
		return err
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, min(limit, 4096)), limit)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) != 0 {
			if err := emit(scanner.Text()); err != nil {
				return err
			}
			if isDone {
				return nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return resourceFailure("response_frame", "bytes", limit, limit+1)
		}
		return err
	}
	return ctx.Err()
}

// Compact raw JSON without decoding numbers or adding HTML escaping.
var streamJSON = sonic.Config{CompactMarshaler: true}.Froze()

// WriteFrame emits one body using the declared downstream framing.
func WriteFrame(writer io.Writer, operation Operation, value Value) error {
	write, err := NewFrameWriter(writer, operation)
	if err != nil {
		return err
	}
	return write(value)
}

// NewFrameWriter resolves framing metadata once for an operation's output stream.
func NewFrameWriter(writer io.Writer, operation Operation) (func(Value) error, error) {
	return newObservedFrameWriter(writer, operation, nil)
}

// NewObservedFrameWriter accounts for downstream frame writes without changing flush policy.
func NewObservedFrameWriter(ctx context.Context, writer io.Writer, operation Operation) (func(Value) error, error) {
	trace, _ := ctx.Value(materializationTraceKey{}).(*MaterializationTrace)
	return newObservedFrameWriter(writer, operation, trace)
}

func newObservedFrameWriter(writer io.Writer, operation Operation, trace *MaterializationTrace) (func(Value) error, error) {
	if operation.Transport != SSE && operation.Transport != NDJSON {
		return nil, fmt.Errorf("operation is not an HTTP event stream")
	}
	name := ""
	var pointer []string
	if operation.Transport == SSE && operation.Framing != nil {
		name = operation.Framing.EventName
		var err error
		pointer, err = parsePointer(operation.Framing.EventNamePath)
		if err != nil {
			return nil, err
		}
	}
	region := EngineRegion{Direction: EncodeEvent, Stage: "transport"}
	if trace != nil {
		writer = observedFrameWriter{writer: writer, trace: trace, region: region}
	}
	return func(value Value) (result error) {
		if value.IsZero() {
			return fmt.Errorf("cannot write an absent JSON frame")
		}
		if trace != nil {
			defer func() {
				if result == nil {
				}
			}()
		}
		if operation.Transport == NDJSON {
			// Native replay and read frames can retain physical JSON line breaks.
			payload := value.Bytes()
			compact, err := streamJSON.MarshalToString(json.RawMessage(payload))
			if err != nil {
				return err
			}
			line := compact + "\n"
			_, err = io.WriteString(writer, line)
			return err
		}
		eventName := name
		if len(pointer) > 0 {
			reader := valueReader{trace: trace, region: region}
			field, err := readValuePointerWithin(value, pointer, &reader)
			if err != nil {
				return err
			}
			eventName, err = readString(field)
			if err != nil || eventName == "" {
				return fmt.Errorf("SSE event name path must resolve to a nonempty string")
			}
		}
		return eventstream.Write(writer, eventName, value.JSONString())
	}, nil
}

type observedFrameWriter struct {
	writer io.Writer
	trace  *MaterializationTrace
	region EngineRegion
}

func (writer observedFrameWriter) Write(payload []byte) (int, error) {
	written, err := writer.writer.Write(payload)
	return written, err
}

func (writer observedFrameWriter) WriteString(payload string) (int, error) {
	written, err := io.WriteString(writer.writer, payload)
	return written, err
}
