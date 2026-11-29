package builtin

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elysia-api/backend/internal/eventstream"
	p "github.com/elysia-api/backend/protocol"
)

const (
	corpusBaseline = "88bc92375e22f4a29aa59d86953d0a0d2a3080c7"
	corpusVersion  = 1
	corpusPath     = "testdata/conversion-corpus-v1.json.gz"
)

type corpusConfig struct {
	Limits       p.Limits `json:"limits"`
	RequestBytes int64    `json:"requestBytes"`
	OperationID  string   `json:"operationId"`
	StartedAt    int64    `json:"startedAt"`
}

type corpusCase struct {
	Name      string                     `json:"name"`
	Owner     string                     `json:"owner"`
	Direction p.Direction                `json:"direction"`
	Input     string                     `json:"input,omitempty"`
	Recipe    string                     `json:"recipe,omitempty"`
	Scope     p.Scope                    `json:"scope"`
	Context   map[string]json.RawMessage `json:"context,omitempty"`
	Sequence  bool                       `json:"sequence,omitempty"`
	SSE       bool                       `json:"sse,omitempty"`
	Sample    bool                       `json:"sample,omitempty"`
	Operation string                     `json:"operation,omitempty"`
	Variant   string                     `json:"variant,omitempty"`
	Limit     int                        `json:"limit,omitempty"`
}

type corpusCounts struct {
	Bytes  int `json:"bytes"`
	Tokens int `json:"tokens,omitempty"`
	Nodes  int `json:"nodes,omitempty"`
	Depth  int `json:"depth,omitempty"`
}

type corpusBody struct {
	Raw    string       `json:"raw"`
	Counts corpusCounts `json:"counts"`
}

type corpusStep struct {
	Stage         string                `json:"stage"`
	InputCounts   *corpusCounts         `json:"inputCounts,omitempty"`
	Bodies        []corpusBody          `json:"bodies,omitempty"`
	SSE           string                `json:"sse,omitempty"`
	Diagnostics   []p.ConversionIssue   `json:"diagnostics,omitempty"`
	Issues        []p.ConversionIssue   `json:"issues,omitempty"`
	CandidateOnly bool                  `json:"candidateOnly,omitempty"`
	Resource      *p.ResourceLimitError `json:"resource,omitempty"`
	Error         string                `json:"error,omitempty"`
}

type corpusRun struct {
	Target string       `json:"target,omitempty"`
	Mode   string       `json:"mode"`
	Steps  []corpusStep `json:"steps"`
}

type corpusRecord struct {
	Case corpusCase  `json:"case"`
	Runs []corpusRun `json:"runs"`
}

type conversionCorpus struct {
	Version     int               `json:"version"`
	Baseline    string            `json:"baseline"`
	Compiler    string            `json:"compiler"`
	GoVersion   string            `json:"goVersion"`
	Config      corpusConfig      `json:"configuration"`
	Definitions map[string]string `json:"definitions"`
	RejectSites []json.RawMessage `json:"rejectSites"`
	Records     []corpusRecord    `json:"records"`
}

type corpusHarness struct {
	t        *testing.T
	ctx      context.Context
	config   corpusConfig
	compiled map[string]*p.Compiled
	policies map[[2]string]*p.CompiledConversion
}

var corpusTranslateExpectedIssues func([]p.ConversionIssue) []p.ConversionIssue

func corpusEqualStep(observed, expected corpusStep) bool {
	if corpusTranslateExpectedIssues != nil {
		expected.Diagnostics = corpusTranslateExpectedIssues(expected.Diagnostics)
		expected.Issues = corpusTranslateExpectedIssues(expected.Issues)
	}
	return reflect.DeepEqual(observed, expected)
}

func newCorpusHarness(t *testing.T, config corpusConfig) corpusHarness {
	t.Helper()
	ctx, err := p.WithRequestBodyLimit(t.Context(), config.RequestBytes)
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := p.NewCompiler(config.Limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	definitions, err := Packages()
	if err != nil {
		t.Fatal(err)
	}
	harness := corpusHarness{t: t, ctx: ctx, config: config, compiled: make(map[string]*p.Compiled, len(definitions)), policies: make(map[[2]string]*p.CompiledConversion)}
	for _, definition := range definitions {
		compiled, issues := compiler.CompilePackage(definition.Bytes())
		if compiled == nil || len(issues) != 0 {
			t.Fatalf("compile corpus package: %v", issues)
		}
		harness.compiled[compiled.Identity().DefinitionID] = compiled
	}
	return harness
}

func readConversionCorpus(t *testing.T) conversionCorpus {
	t.Helper()
	file, err := os.Open(filepath.FromSlash(corpusPath))
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("frozen conversion corpus not present; skipping local oracle test")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	var corpus conversionCorpus
	if err := decoder.Decode(&corpus); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		t.Fatalf("corpus trailer: %v", err)
	}
	if corpus.Version != corpusVersion || corpus.Baseline != corpusBaseline || corpus.Compiler == "" || corpus.GoVersion == "" {
		t.Fatalf("invalid oracle provenance: version=%d revision=%s compiler=%s Go=%s", corpus.Version, corpus.Baseline, corpus.Compiler, corpus.GoVersion)
	}
	return corpus
}

func TestConversionCorpusReplay(t *testing.T) {
	corpus := readConversionCorpus(t)
	harness := newCorpusHarness(t, corpus.Config)
	for _, record := range corpus.Records {
		t.Run(record.Case.Owner+"/"+record.Case.Name, func(t *testing.T) {
			caseHarness := harness
			caseHarness.t = t
			actual := caseHarness.run(record.Case)
			if len(actual) != len(record.Runs) {
				t.Fatalf("runs: got %d, want %d", len(actual), len(record.Runs))
			}
			for index, want := range record.Runs {
				got := actual[index]
				if got.Target != want.Target || got.Mode != want.Mode || len(got.Steps) != len(want.Steps) {
					t.Fatalf("run %d: %s/%s (%d steps), want %s/%s (%d steps)\ngot: %s", index, got.Mode, got.Target, len(got.Steps), want.Mode, want.Target, len(want.Steps), corpusSummary(got.Steps))
				}
				for step, expected := range want.Steps {
					if observed := got.Steps[step]; !corpusEqualStep(observed, expected) {
						t.Fatalf("%s/%s step %d (%s):\ngot  %s\nwant %s", want.Mode, want.Target, step, expected.Stage, corpusSummary(observed), corpusSummary(expected))
					}
				}
			}
		})
	}
}

func corpusSummary(value any) string {
	raw, _ := json.Marshal(value)
	if len(raw) > 1200 {
		return string(raw[:1200]) + fmt.Sprintf("… (%d bytes)", len(raw))
	}
	return string(raw)
}

func corpusJSONBody(raw string) corpusBody {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	counts := corpusCounts{Bytes: len(raw)}
	for depth := 0; ; {
		token, err := decoder.Token()
		if err != nil {
			if err != io.EOF || !json.Valid([]byte(raw)) {
				counts = corpusCounts{Bytes: len(raw)}
			}
			break
		}
		counts.Tokens++
		if delimiter, ok := token.(json.Delim); ok {
			switch delimiter {
			case '{', '[':
				depth++
				counts.Depth = max(counts.Depth, depth)
			case '}', ']':
				depth--
			}
		}
	}
	counts.Nodes = counts.Tokens
	return corpusBody{Raw: raw, Counts: counts}
}

func (h corpusHarness) semanticBody(value any) corpusBody {
	h.t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		h.t.Fatal(err)
	}
	return corpusJSONBody(string(raw))
}

var corpusBoundaryObserver func(mode, target, stage string, failed bool)

func corpusRecordStep(run *corpusRun, stage string, sink *p.DiagnosticSink, err error, bodies ...corpusBody) *corpusStep {
	if corpusBoundaryObserver != nil {
		corpusBoundaryObserver(run.Mode, run.Target, stage, err != nil)
	}
	run.Steps = append(run.Steps, corpusMakeStep(stage, sink, err, bodies...))
	return &run.Steps[len(run.Steps)-1]
}

func corpusMakeStep(stage string, sink *p.DiagnosticSink, err error, bodies ...corpusBody) corpusStep {
	step := corpusStep{Stage: stage, Bodies: bodies}
	if sink != nil {
		step.Diagnostics = slices.Clone(sink.Issues())
	}
	if err != nil {
		if conversion, ok := errors.AsType[*p.ConversionError](err); ok {
			step.Issues = conversion.Issues
			step.CandidateOnly = conversion.CandidateOnly
		} else {
			step.Error = err.Error()
		}
		step.Resource, _ = errors.AsType[*p.ResourceLimitError](err)
	}
	return step
}

func (h corpusHarness) options(fixture corpusCase) p.EvaluationContext {
	h.t.Helper()
	options := p.EvaluationContext{Scope: fixture.Scope, State: p.NewEvaluationState(), Diagnostics: new(p.DiagnosticSink)}
	if len(fixture.Context) != 0 {
		options.Values = make(p.Object, len(fixture.Context))
		for key, raw := range fixture.Context {
			value, err := p.ParseValue(raw)
			if err != nil {
				h.t.Fatal(err)
			}
			options.Values[key] = value
		}
	}
	options, err := options.WithOperation(h.config.OperationID, h.config.StartedAt)
	if err != nil {
		h.t.Fatal(err)
	}
	return options
}

func (h corpusHarness) run(fixture corpusCase) []corpusRun {
	h.t.Helper()
	owner := h.compiled[fixture.Owner]
	if owner == nil {
		h.t.Fatalf("missing corpus protocol %q", fixture.Owner)
	}
	if fixture.Variant == "mutation-limit" || fixture.Variant == "state-limit" {
		return h.runAuxiliaryLimit(fixture)
	}
	switch fixture.Direction {
	case p.DecodeRequest, p.EncodeRequest, p.DecodeResponse, p.EncodeResponse:
		return h.runDocument(owner, fixture)
	case p.DecodeEvent, p.EncodeEvent:
		return h.runStream(owner, fixture)
	default:
		h.t.Fatalf("unhandled corpus direction %q", fixture.Direction)
		return nil
	}
}

func (h corpusHarness) runDocument(owner *p.Compiled, fixture corpusCase) []corpusRun {
	direct := corpusRun{Target: fixture.Owner, Mode: "direct"}
	options := h.options(fixture)
	defer options.State.Release()
	var semantic any
	var err error
	input := corpusInput(fixture, h.config)
	switch fixture.Direction {
	case p.DecodeRequest, p.DecodeResponse:
		semantic, err = h.decodeDocument(&direct, owner, fixture, input, options)
	case p.EncodeRequest:
		semantic, err = p.DecodeRequestContract([]byte(input))
	case p.EncodeResponse:
		response := new(p.Response)
		err = json.Unmarshal([]byte(input), response)
		semantic = response
	}
	if err != nil {
		if len(direct.Steps) == 0 {
			corpusRecordStep(&direct, "read-fixture", options.Diagnostics, err)
		}
		return []corpusRun{direct}
	}
	if fixture.Direction == p.EncodeRequest || fixture.Direction == p.EncodeResponse {
		wire, err := h.encodeDocument(&direct, owner, semantic, options)
		if err != nil {
			return []corpusRun{direct}
		}
		decode := fixture
		decode.Direction = p.DecodeResponse
		if fixture.Direction == p.EncodeRequest {
			decode.Direction = p.DecodeRequest
		}
		semantic, err = h.decodeDocument(&direct, owner, decode, wire, options)
		if err != nil {
			return []corpusRun{direct}
		}
	}
	runs := []corpusRun{direct}
	for _, target := range slices.Sorted(maps.Keys(h.compiled)) {
		mode := "mapped"
		if target == fixture.Owner {
			mode = "same-wire"
		}
		run := corpusRun{Target: target, Mode: mode}
		out := h.options(fixture)
		_, _ = h.encodeDocument(&run, h.compiled[target], semantic, out)
		out.State.Release()
		runs = append(runs, run)
		if target != fixture.Owner && fixture.Variant != "wire-bytes" {
			runs = append(runs, h.runDocumentPolicy(fixture, owner, h.compiled[target], semantic, "compatible"))
		}
	}
	if fixture.Variant == "response-policy" {
		for _, targetID := range []string{p.PresetAnthropicID, p.PresetGeminiID} {
			runs = append(runs, h.runDocumentPolicy(fixture, owner, h.compiled[targetID], semantic, "strict"))
		}
	}
	if fixture.Variant == "native-scope-edit" {
		for _, mode := range []string{"changed-scope", "changed-model", "native-stripped"} {
			out := h.options(fixture)
			request := semantic.(*p.Request).Clone()
			switch mode {
			case "changed-scope":
				out.Scope.Account = "other-account"
			case "changed-model":
				request.Model = p.StringValue("edited-model")
			case "native-stripped":
				request.Native = nil
			}
			run := corpusRun{Target: fixture.Owner, Mode: mode}
			_, _ = h.encodeDocument(&run, owner, request, out)
			out.State.Release()
			runs = append(runs, run)
		}
	}
	return runs
}

func (h corpusHarness) defaultPolicy(ingress, upstream *p.Compiled) *p.CompiledConversion {
	h.t.Helper()
	key := [2]string{ingress.Identity().DefinitionID, upstream.Identity().DefinitionID}
	if conversion := h.policies[key]; conversion != nil {
		return conversion
	}
	conversion, err := p.ResolveConversion(p.DefaultConversionPolicy(ingress, upstream))
	if err != nil {
		h.t.Fatal(err)
	}
	h.policies[key] = conversion
	return conversion
}

func (h corpusHarness) runDocumentPolicy(fixture corpusCase, source, target *p.Compiled, semantic any, mode string) corpusRun {
	run := corpusRun{Target: target.Identity().DefinitionID, Mode: "policy-" + mode}
	options := h.options(fixture)
	defer options.State.Release()
	route := p.ConversionContext{Source: source.Identity(), Target: target.Identity(), Scope: fixture.Scope, Transport: p.HTTPJSON}
	var projected any
	var err error
	stage := "request_policy"
	switch value := semantic.(type) {
	case *p.Request:
		projected, err = h.defaultPolicy(source, target).Request(h.ctx, value.Clone(), route, options.Diagnostics)
	case *p.Response:
		stage = "response_policy"
		conversion := h.defaultPolicy(target, source)
		if mode == "strict" {
			policy := p.DefaultConversionPolicy(target, source)
			policy.Mode = mode
			conversion, err = p.ResolveConversion(policy)
			if err != nil {
				h.t.Fatal(err)
			}
		}
		projected, err = conversion.Response(h.ctx, value, route, options.Diagnostics)
	}
	step := corpusRecordStep(&run, stage, options.Diagnostics, err)
	if err == nil {
		step.Bodies = []corpusBody{h.semanticBody(projected)}
		_, _ = h.encodeDocument(&run, target, projected, options)
	}
	return run
}

func (h corpusHarness) decodeDocument(run *corpusRun, owner *p.Compiled, fixture corpusCase, input string, options p.EvaluationContext) (semantic any, err error) {
	var limitErr error
	ctx := h.ctx
	if fixture.Variant == "wire-bytes" {
		ctx, limitErr = p.WithRequestBodyLimit(h.t.Context(), int64(fixture.Limit))
	}
	if limitErr != nil {
		h.t.Fatal(limitErr)
	}
	if fixture.Direction == p.DecodeRequest {
		semantic, err = owner.DecodeRequest(ctx, []byte(input), options)
	} else {
		semantic, err = owner.DecodeResponse(ctx, []byte(input), options)
	}
	step := corpusRecordStep(run, string(fixture.Direction), options.Diagnostics, err)
	counts := corpusJSONBody(input).Counts
	step.InputCounts = &counts
	if err == nil {
		step.Bodies = []corpusBody{h.semanticBody(semantic)}
	}
	return semantic, err
}

func (h corpusHarness) encodeDocument(run *corpusRun, target *p.Compiled, semantic any, options p.EvaluationContext) (string, error) {
	var raw []byte
	var err error
	switch value := semantic.(type) {
	case *p.Request:
		request := value.Clone()
		options.ClientOutput = request.ClientOutput
		raw, err = target.EncodeRequest(h.ctx, request, options)
		step := corpusRecordStep(run, "encode_request", options.Diagnostics, err)
		if err == nil {
			step.Bodies = []corpusBody{corpusJSONBody(string(raw))}
			wire, parseErr := p.ParseValue(raw)
			if parseErr != nil {
				h.t.Fatal(parseErr)
			}
			err = target.ValidateRequestOutput(h.ctx, wire, options)
			corpusRecordStep(run, "validate_request_output", options.Diagnostics, err)
		}
	case *p.Response:
		copy := *value
		raw, err = target.EncodeResponse(h.ctx, &copy, options)
		step := corpusRecordStep(run, "encode_response", options.Diagnostics, err)
		if err == nil {
			step.Bodies = []corpusBody{corpusJSONBody(string(raw))}
		}
	default:
		h.t.Fatalf("unexpected corpus semantic type %T", semantic)
	}
	return string(raw), err
}

func corpusStreamOperation(t *testing.T, compiled *p.Compiled) p.Operation {
	t.Helper()
	operation, ok := compiled.Operation("stream")
	if !ok || operation.Transport != p.SSE {
		t.Fatalf("%s lacks its SSE operation", compiled.Identity().DefinitionID)
	}
	return operation
}

func (h corpusHarness) runStream(owner *p.Compiled, fixture corpusCase) []corpusRun {
	var runs []corpusRun
	var frames []*p.EventFrame
	if fixture.Direction == p.DecodeEvent {
		var result corpusRun
		var err error
		result, frames, err = h.decodeStream(owner, fixture)
		runs = append(runs, result)
		if err != nil {
			return runs
		}
	} else {
		for _, raw := range h.streamInputs(fixture) {
			var event p.Event
			if err := raw.Decode(&event); err != nil {
				h.t.Fatal(err)
			}
			frames = append(frames, &p.EventFrame{Events: []p.Event{event}})
		}
	}
	for _, target := range slices.Sorted(maps.Keys(h.compiled)) {
		mode := "mapped"
		if fixture.Owner == target {
			mode = "same-wire"
			if fixture.Direction == p.EncodeEvent {
				mode = "direct"
			}
		}
		runs = append(runs, h.encodeStream(h.compiled[target], fixture, frames, mode))
		if fixture.Owner != target && fixture.Direction == p.DecodeEvent {
			runs = append(runs, h.encodeStream(h.compiled[target], fixture, frames, "policy-compatible"))
		}
	}
	if fixture.Direction == p.DecodeEvent {
		runs = append(runs, h.encodeStream(owner, fixture, frames, "native-stripped"))
		if fixture.Variant == "write-failure" {
			runs = append(runs, h.encodeStream(owner, fixture, frames, "failed-write"))
		}
	}
	return runs
}

func (h corpusHarness) streamInputs(fixture corpusCase) []p.Value {
	h.t.Helper()
	input := []json.RawMessage{json.RawMessage(fixture.Input)}
	if fixture.Sequence {
		if err := json.Unmarshal([]byte(fixture.Input), &input); err != nil {
			h.t.Fatal(err)
		}
	}
	values := make([]p.Value, len(input))
	for index, raw := range input {
		value, err := p.ParseValue(raw)
		if err != nil {
			h.t.Fatal(err)
		}
		values[index] = value
	}
	return values
}

func (h corpusHarness) decodeStream(owner *p.Compiled, fixture corpusCase) (corpusRun, []*p.EventFrame, error) {
	run := corpusRun{Target: fixture.Owner, Mode: "direct"}
	options := h.options(fixture)
	defer options.State.Release()
	validation, err := owner.NewWireInputStreamValidation(options.Scope)
	if err != nil {
		h.t.Fatal(err)
	}
	defer validation.Release()
	replay, err := p.NewEventReplay(owner.Target(p.EncodeEvent, options.Scope), owner.ResourceLimits())
	if err != nil {
		h.t.Fatal(err)
	}
	defer replay.Release()
	if err := p.NewStreamBudget(owner.ResourceLimits()).Bind(options.State, validation, replay); err != nil {
		h.t.Fatal(err)
	}
	operation := corpusStreamOperation(h.t, owner)
	input := fixture.Input
	if !fixture.SSE {
		var framed bytes.Buffer
		write, err := p.NewFrameWriter(&framed, operation)
		if err != nil {
			h.t.Fatal(err)
		}
		for _, frame := range h.streamInputs(fixture) {
			if err := write(frame); err != nil {
				h.t.Fatal(err)
			}
		}
		if err := corpusStreamEnd(&framed, operation); err != nil {
			h.t.Fatal(err)
		}
		input = framed.String()
	}
	corpusRecordStep(&run, "source_sse", nil, nil).SSE = input
	var frames []*p.EventFrame
	err = p.ReadFrames(h.ctx, strings.NewReader(input), operation, owner.ResourceLimits().BufferBytes, func(value p.Value, metadata p.Object) error {
		options.Values = maps.Clone(options.Values)
		if options.Values == nil {
			options.Values = make(p.Object)
		}
		maps.Copy(options.Values, metadata)
		frame, err := validation.DecodeFrame(h.ctx, value, options)
		step := corpusRecordStep(&run, "decode_event", options.Diagnostics, err, corpusJSONBody(value.JSONString()))
		if err != nil {
			return err
		}
		step.Bodies = append(step.Bodies, h.semanticBody(frame.Events))
		for index, event := range frame.Events {
			if _, err := frame.ConsumeEvent(replay, index, event); err != nil {
				corpusRecordStep(&run, "source_replay", options.Diagnostics, err)
				return err
			}
		}
		frames = append(frames, frame)
		return nil
	})
	corpusRecordStep(&run, "read_sse", options.Diagnostics, err)
	if err == nil {
		err = validation.Finish()
		corpusRecordStep(&run, "source_wire_finish", options.Diagnostics, err)
	}
	if err == nil {
		err = replay.Finish()
		corpusRecordStep(&run, "source_replay_finish", options.Diagnostics, err)
	}
	return run, frames, err
}

func (h corpusHarness) encodeStream(target *p.Compiled, fixture corpusCase, frames []*p.EventFrame, mode string) corpusRun {
	run := corpusRun{Target: target.Identity().DefinitionID, Mode: mode}
	options := h.options(fixture)
	defer options.State.Release()
	validation, err := target.NewWireStreamValidation(options.Scope)
	if err != nil {
		h.t.Fatal(err)
	}
	defer validation.Release()
	options = options.WithOutputStream(validation)
	var conversion *p.CompiledConversion
	var route p.ConversionContext
	var eventState *p.ConversionEventState
	var replay *p.EventReplay
	if mode == "policy-compatible" {
		source := h.compiled[fixture.Owner]
		conversion = h.defaultPolicy(target, source)
		route = (p.ConversionContext{Source: source.Identity(), Target: target.Identity(), Scope: fixture.Scope, Transport: p.SSE,
			Delivery: &p.DeliveryState{ID: p.StringValue(h.config.OperationID), Created: h.semanticValue(h.config.StartedAt)}}).WithOperation(options)
		eventState = p.NewConversionEventState(conversion, route)
		defer eventState.Release()
		replay, err = p.NewEventReplay(target.Target(p.EncodeEvent, options.Scope), target.ResourceLimits())
		if err != nil {
			h.t.Fatal(err)
		}
		defer replay.Release()
		options = options.WithConversion(conversion, route)
	}
	if err := p.NewStreamBudget(target.ResourceLimits()).Bind(options.State, validation); err != nil {
		h.t.Fatal(err)
	}
	operation := corpusStreamOperation(h.t, target)
	var framed bytes.Buffer
	write, err := p.NewFrameWriter(&framed, operation)
	if err != nil {
		h.t.Fatal(err)
	}
	consume := func(stage string, batch []p.Value, err error) bool {
		step := corpusRecordStep(&run, stage, options.Diagnostics, err)
		if err != nil || len(batch) == 0 {
			return err == nil
		}
		framed.Reset()
		for _, frame := range batch {
			step.Bodies = append(step.Bodies, corpusJSONBody(frame.JSONString()))
		}
		for _, frame := range batch {
			if err = validation.Consume(h.ctx, frame); err != nil {
				corpusRecordStep(&run, "target_wire_validate", options.Diagnostics, err)
				return false
			}
			if mode == "failed-write" {
				err = p.WriteFrame(corpusFailingWriter{}, operation, frame)
			} else {
				err = write(frame)
			}
			if err != nil {
				validation.AbortDelivery()
				corpusRecordStep(&run, "write_sse", options.Diagnostics, err)
				return false
			}
			step.SSE = framed.String()
		}
		if err = validation.CommitDelivery(); err != nil {
			corpusRecordStep(&run, "commit_delivery", options.Diagnostics, err)
			return false
		}
		return true
	}
	project := func(events []p.Event) (projected []p.Event, err error) {
		for _, event := range events {
			updated, err := conversion.Event(h.ctx, event, route, options.Diagnostics)
			if err != nil {
				return nil, err
			}
			accepted, err := replay.Consume(updated)
			if err != nil {
				return nil, err
			}
			if accepted {
				projected = append(projected, updated)
			}
		}
		return projected, nil
	}
	hasFailure := false
	for _, frame := range frames {
		for _, event := range frame.Events {
			hasFailure = hasFailure || event.Type == p.OperationFailed || event.Type == p.OperationCancelled
		}
		if mode == "native-stripped" {
			frame = &p.EventFrame{Events: frame.Events}
		}
		var batch []p.Value
		if conversion == nil {
			batch, err = target.EncodeFrame(h.ctx, frame, options)
		} else {
			var projected []p.Event
			route, err = conversion.WithFrameUsage(route, frame.Events)
			for _, event := range frame.Events {
				if err != nil {
					break
				}
				var queued, next []p.Event
				queued, err = eventState.PushContext(h.ctx, event)
				if err == nil {
					next, err = project(queued)
					projected = append(projected, next...)
				}
			}
			if err != nil {
				corpusRecordStep(&run, "event_policy", options.Diagnostics, err)
				return run
			}
			corpusRecordStep(&run, "event_policy", options.Diagnostics, nil, h.semanticBody(projected))
			if len(frame.Events) > 0 && len(projected) == 0 {
				continue
			}
			if eventState.Buffered {
				frame = &p.EventFrame{Events: projected}
			}
			batch, err = target.EncodeConvertedFrame(h.ctx, frame, projected, options.WithConversion(conversion, route))
		}
		if !consume("encode_event", batch, err) {
			return run
		}
	}
	if conversion != nil {
		queued, err := eventState.Drain()
		if err == nil {
			route, err = conversion.WithFrameUsage(route, queued)
		}
		if err == nil {
			queued, err = project(queued)
		}
		corpusRecordStep(&run, "finish_event_policy", options.Diagnostics, err)
		if err != nil {
			return run
		}
		for _, event := range queued {
			batch, err := target.EncodeFrames(h.ctx, event, options.WithConversion(conversion, route))
			if !consume("encode_policy_tail", batch, err) {
				return run
			}
		}
		err = replay.Finish()
		corpusRecordStep(&run, "target_replay_finish", options.Diagnostics, err)
		if err != nil {
			return run
		}
		options = options.WithConversion(conversion, route)
	}
	tail, err := target.FinishEvents(h.ctx, options)
	if !consume("finish_events", tail, err) {
		return run
	}
	err = validation.Finish()
	corpusRecordStep(&run, "target_wire_finish", options.Diagnostics, err)
	if err == nil && !hasFailure {
		framed.Reset()
		err = corpusStreamEnd(&framed, operation)
		corpusRecordStep(&run, "target_sse_end", options.Diagnostics, err).SSE = framed.String()
	}
	return run
}

type corpusFailingWriter struct{}

func (corpusFailingWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func (h corpusHarness) semanticValue(value any) p.Value {
	h.t.Helper()
	encoded, err := p.EncodeValue(value)
	if err != nil {
		h.t.Fatal(err)
	}
	return encoded
}

func corpusStreamEnd(writer io.Writer, operation p.Operation) error {
	if operation.Framing != nil && len(operation.Framing.Done) > 0 {
		return eventstream.Write(writer, "", operation.Framing.Done[0])
	}
	return nil
}
