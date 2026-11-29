package protocol

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elysia-api/backend/internal/eventstream"
)

type vmFrozenBody struct {
	Raw string
}

type vmFrozenStep struct {
	Stage         string
	Bodies        []vmFrozenBody
	SSE           string
	Diagnostics   []ConversionIssue
	Issues        []ConversionIssue
	CandidateOnly bool
	Resource      *ResourceLimitError
	Error         string
}

type vmFrozenRun struct {
	Target, Mode string
	Steps        []vmFrozenStep
}

func TestVMHostAndNativeStrippedStreamFrozenOracle(t *testing.T) {
	corpus := readVMFrozenCorpus(t)
	presets := vmFrozenCorpusPresets(t)
	ctx := t.Context()
	var authored, stripped int
	for _, record := range corpus.Records {
		fixture := record.Case
		if fixture.Direction != EncodeEvent && fixture.Direction != DecodeEvent {
			continue
		}
		for _, want := range record.Runs {
			if fixture.Direction == DecodeEvent && want.Mode != "native-stripped" {
				continue
			}
			t.Run(fixture.Owner+"/"+fixture.Name+"/"+want.Mode+"/"+want.Target, func(t *testing.T) {
				options := corpus.options(t, fixture).WithDocumentInstructions()
				traceContext := ctx
				var frames []*EventFrame
				if fixture.Direction == EncodeEvent {
					var err error
					frames, err = frozenHostEventFrames(fixture)
					if err != nil {
						t.Fatal(err)
					}
					authored++
				} else {
					frames = frozenSourceEventFrames(t, traceContext, presets[fixture.Owner], fixture, options)
					stripped++
				}
				got := runFrozenHostEventFrames(t, traceContext, presets[want.Target], frames, options)
				if !reflect.DeepEqual(got, want.Steps) {
					for index := range min(len(got), len(want.Steps)) {
						if !reflect.DeepEqual(got[index], want.Steps[index]) {
							t.Fatalf("frozen frame step %d differs\ngot  %+v\nwant %+v", index, got[index], want.Steps[index])
						}
					}
					t.Fatalf("frame transcript ended at %d steps, want %d", len(got), len(want.Steps))
				}
			})
		}
	}
	if authored == 0 || stripped == 0 {
		t.Fatalf("missing frozen host stream coverage: authored=%d native-stripped=%d", authored, stripped)
	}
}

func frozenHostEventFrames(fixture vmFrozenCorpusCase) ([]*EventFrame, error) {
	value, err := ParseValue([]byte(fixture.Input))
	if err != nil {
		return nil, err
	}
	inputs := []Value{value}
	if fixture.Sequence {
		inputs, err = readArray(value)
		if err != nil {
			return nil, err
		}
	}
	frames := make([]*EventFrame, len(inputs))
	for index, input := range inputs {
		var event Event
		if err := input.Decode(&event); err != nil {
			return nil, err
		}
		frames[index] = &EventFrame{Events: []Event{event}}
	}
	return frames, nil
}

func frozenSourceEventFrames(t *testing.T, ctx context.Context, source *Compiled, fixture vmFrozenCorpusCase, options EvaluationContext) []*EventFrame {
	t.Helper()
	options.State = NewEvaluationState()
	defer options.State.Release()
	validation, err := source.NewWireInputStreamValidation(options.Scope)
	if err != nil {
		t.Fatal(err)
	}
	defer validation.Release()
	replay, err := NewEventReplay(source.target(EncodeEvent, options), source.limits)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Release()
	if err := NewStreamBudget(source.limits).Bind(options.State, validation, replay); err != nil {
		t.Fatal(err)
	}
	var frames []*EventFrame
	consume := func(value Value, metadata Object) error {
		options.Values = maps.Clone(options.Values)
		if options.Values == nil {
			options.Values = Object{}
		}
		maps.Copy(options.Values, metadata)
		frame, err := decodeVerificationFrame(ctx, source, DecodeEvent, value, options, validation)
		if err != nil {
			return err
		}
		for index, event := range frame.Events {
			if _, err := frame.ConsumeEvent(replay, index, event); err != nil {
				return err
			}
		}
		frames = append(frames, &EventFrame{Events: frame.Events})
		return nil
	}
	operation, _ := source.Operation("stream")
	input := fixture.Input
	if !fixture.SSE {
		wire, err := ParseValue([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		values := []Value{wire}
		if fixture.Sequence {
			values, err = readArray(wire)
			if err != nil {
				t.Fatal(err)
			}
		}
		var framed bytes.Buffer
		write, err := NewFrameWriter(&framed, operation)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if err := write(value); err != nil {
				t.Fatal(err)
			}
		}
		if err := frozenStreamMarker(&framed, operation); err != nil {
			t.Fatal(err)
		}
		input = framed.String()
	}
	if err := ReadFrames(ctx, strings.NewReader(input), operation, source.limits.BufferBytes, consume); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(validation.Finish(), replay.Finish()); err != nil {
		t.Fatal(err)
	}
	return frames
}

func runFrozenHostEventFrames(t *testing.T, ctx context.Context, compiled *Compiled, inputs []*EventFrame, options EvaluationContext) []vmFrozenStep {
	t.Helper()
	options.State, options.Diagnostics = NewEvaluationState(), &DiagnosticSink{}
	defer options.State.Release()
	validation, err := compiled.NewWireStreamValidation(options.Scope)
	if err != nil {
		t.Fatal(err)
	}
	defer validation.Release()
	if err := NewStreamBudget(compiled.limits).Bind(options.State, validation); err != nil {
		t.Fatal(err)
	}
	options = options.WithOutputStream(validation)
	operation, _ := compiled.Operation("stream")
	var framed bytes.Buffer
	write, err := NewFrameWriter(&framed, operation)
	if err != nil {
		t.Fatal(err)
	}
	var transcript []vmFrozenStep
	record := func(stage string, err error) *vmFrozenStep {
		step := vmFrozenStep{Stage: stage, Diagnostics: slices.Clone(options.Diagnostics.Issues())}
		if failure, ok := errors.AsType[*ConversionError](err); ok {
			step.Issues, step.CandidateOnly = failure.Issues, failure.CandidateOnly
		} else if err != nil {
			step.Error = err.Error()
		}
		step.Resource, _ = errors.AsType[*ResourceLimitError](err)
		transcript = append(transcript, step)
		return &transcript[len(transcript)-1]
	}
	emit := func(stage string, batch []Value, err error) bool {
		step := record(stage, err)
		if err != nil || len(batch) == 0 {
			return err == nil
		}
		framed.Reset()
		for _, frame := range batch {
			step.Bodies = append(step.Bodies, vmFrozenBody{Raw: frame.JSONString()})
		}
		for _, frame := range batch {
			if err := validation.Consume(ctx, frame); err != nil {
				record("target_wire_validate", err)
				return false
			}
			if err := write(frame); err != nil {
				validation.AbortDelivery()
				record("write_sse", err)
				return false
			}
			step.SSE = framed.String()
		}
		if err := validation.CommitDelivery(); err != nil {
			record("commit_delivery", err)
			return false
		}
		return true
	}
	hasFailure := false
	for _, frame := range inputs {
		for _, event := range frame.Events {
			hasFailure = hasFailure || event.Type == OperationFailed || event.Type == OperationCancelled
		}
		batch, err := compiled.encodeFrame(ctx, EncodeEvent, frame, options)
		if !emit("encode_event", batch, err) {
			return transcript
		}
	}
	tail, err := compiled.finishEvents(ctx, EncodeEvent, options)
	if !emit("finish_events", tail, err) {
		return transcript
	}
	err = validation.Finish()
	record("target_wire_finish", err)
	if err == nil && !hasFailure {
		framed.Reset()
		err = frozenStreamMarker(&framed, operation)
		record("target_sse_end", err).SSE = framed.String()
	}
	return transcript
}

func frozenStreamMarker(buffer *bytes.Buffer, operation Operation) error {
	if operation.Framing != nil && len(operation.Framing.Done) != 0 {
		return eventstream.Write(buffer, "", operation.Framing.Done[0])
	}
	return nil
}
