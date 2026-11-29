package protocol

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestVMAnthropicFrozenEventBufferBoundary(t *testing.T) {
	const name = "sample/declared-signed-stream-reasoning-encode"
	const owner = PresetAnthropicID
	file, err := os.Open("builtin/testdata/conversion-corpus-supplement-v1.json.gz")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("frozen conversion supplement corpus not present; skipping local oracle test")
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
	var supplement struct {
		Counts []struct {
			Case   string
			Phases []struct {
				Mode, Target, Stage string
				Observation         struct{ PeakEvaluationBufferBytes int }
			}
		}
	}
	if err := json.NewDecoder(reader).Decode(&supplement); err != nil {
		t.Fatal(err)
	}
	var exact int
	for _, record := range supplement.Counts {
		if record.Case == owner+"/"+name && len(record.Phases) > 0 {
			phase := record.Phases[0]
			if phase.Mode == "direct" && phase.Target == owner && phase.Stage == "encode_event" {
				exact = phase.Observation.PeakEvaluationBufferBytes
			}
		}
	}
	if exact != 193 {
		t.Fatalf("frozen emission checkpoint missing: %d", exact)
	}
	corpus := readVMFrozenCorpus(t)
	var fixture vmFrozenCorpusCase
	for _, record := range corpus.Records {
		if record.Case.Owner == owner && record.Case.Name == name {
			fixture = record.Case
			break
		}
	}
	var events []Event
	if err := json.Unmarshal([]byte(fixture.Input), &events); err != nil || len(events) == 0 {
		t.Fatalf("frozen event input missing: %v", err)
	}
	event := events[0]
	compiled := loadVMPreset(t, "anthropic")
	for _, test := range []struct {
		name  string
		limit int
	}{{"exact", exact}, {"plus-one", exact - 1}} {
		t.Run(test.name, func(t *testing.T) {
			options := corpus.options(t, fixture)
			options.State = NewEvaluationState()
			defer options.State.Release()
			options, transaction, err := compiled.beginPackageTransaction(EncodeEvent, options)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { transaction.finish(err) }()
			state, _, _, err := preparePlannedCoreEncoding(t.Context(), compiled, EncodeEvent, &event, options)
			if err != nil {
				t.Fatal(err)
			}
			state.budget.limits.BufferBytes = test.limit
			pending, err := buildMeteredWireEmission(compiled.mappings[EncodeEvent], state, nil)
			if test.limit == exact {
				logicalBytes := pending.frameBytes
				if pending.frameSequence == nil {
					logicalBytes = pending.output.bytes
				}
				if err != nil || logicalBytes != exact {
					t.Fatalf("VM emission lost the frozen logical batch size: bytes=%d err=%v", logicalBytes, err)
				}
				return
			}
			failure, ok := errors.AsType[*ResourceLimitError](err)
			path := mappingErrorPath("", err)
			if !ok || failure.Domain != "evaluation" || failure.Metric != "bytes" || failure.Limit != test.limit || failure.Observed != exact || !strings.HasPrefix(path, "/mapping/") {
				t.Fatalf("frozen byte +1 lost its first evaluation error: path=%s failure=%+v err=%v", path, failure, err)
			}
			t.Logf("frozen byte +1 rejected before emission at %s: %v", path, failure)
		})
	}
}
