package protocol

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

type vmFrozenCorpusCase struct {
	Name, Owner, Input, Variant string
	Direction                   Direction
	Scope                       Scope
	Context                     map[string]json.RawMessage
	Sequence, SSE               bool
}

type vmFrozenCorpusRecords struct {
	Configuration struct {
		RequestBytes int64
		OperationID  string
		StartedAt    int64
	}
	Records []struct {
		Case vmFrozenCorpusCase
		Runs []vmFrozenRun
	}
}

func readVMFrozenCorpus(t *testing.T) vmFrozenCorpusRecords {
	t.Helper()
	file, err := os.Open("builtin/testdata/conversion-corpus-v1.json.gz")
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
	var corpus vmFrozenCorpusRecords
	if err := json.NewDecoder(reader).Decode(&corpus); err != nil {
		t.Fatal(err)
	}
	return corpus
}

func (corpus vmFrozenCorpusRecords) options(t *testing.T, fixture vmFrozenCorpusCase) EvaluationContext {
	t.Helper()
	options, err := (EvaluationContext{Scope: fixture.Scope}).WithOperation(corpus.Configuration.OperationID, corpus.Configuration.StartedAt)
	if err != nil {
		t.Fatal(err)
	}
	if fixture.Context != nil {
		options.Values = make(Object, len(fixture.Context))
		for key, raw := range fixture.Context {
			value, err := ParseValue(raw)
			if err != nil {
				t.Fatal(err)
			}
			options.Values[key] = value
		}
	}
	return options
}

func vmFrozenCorpusPresets(t *testing.T) map[string]*Compiled {
	t.Helper()
	entries := make(map[string]*Compiled, 4)
	for _, folder := range []string{"openai-chat", "anthropic", "openai-responses", "google-generate-content"} {
		compiled := loadVMPreset(t, folder)
		entries[compiled.identity.DefinitionID] = compiled
	}
	return entries
}

func TestVMNativeStrippedRequestFrozenOracle(t *testing.T) {
	corpus := readVMFrozenCorpus(t)
	var found bool
	for _, record := range corpus.Records {
		fixture := record.Case
		if fixture.Direction != DecodeRequest || fixture.Variant != "native-scope-edit" {
			continue
		}
		for _, run := range record.Runs {
			if run.Mode != "native-stripped" {
				continue
			}
			found = true
			compiled := loadVMPreset(t, "openai-chat")
			ctx, err := WithRequestBodyLimit(t.Context(), corpus.Configuration.RequestBytes)
			if err != nil {
				t.Fatal(err)
			}
			options := corpus.options(t, fixture)
			request, err := compiled.DecodeRequest(ctx, []byte(fixture.Input), options)
			if err != nil {
				t.Fatal(err)
			}
			if request.Native == nil {
				t.Fatal("scope fixture lost its native input before explicit omission")
			}
			conversion, err := ResolveConversion(ConversionPolicy{SchemaVersion: ConversionPolicySchemaVersion, ID: "frozen-unedited", Mode: "strict"})
			if err != nil {
				t.Fatal(err)
			}
			route := ConversionContext{Source: compiled.identity, Target: compiled.identity, Scope: options.Scope, Transport: HTTPJSON}
			requestWithoutNative, err := conversion.Request(ctx, request, route, nil)
			if err != nil {
				t.Fatal(err)
			}
			requestWithoutNative.Native = nil
			options.ClientOutput = requestWithoutNative.ClientOutput
			wire, err := compiled.EncodeRequestValue(ctx, requestWithoutNative, options)
			if len(run.Steps) != 2 || run.Steps[0].Stage != "encode_request" || run.Steps[1].Stage != "validate_request_output" || len(run.Steps[0].Bodies) != 1 {
				t.Fatalf("frozen native omission lost its output/validation steps: %+v", run.Steps)
			}
			if err != nil || wire.JSONString() != run.Steps[0].Bodies[0].Raw {
				t.Fatalf("native-stripped wire = %s (err=%v), want %s", wire.JSONString(), err, run.Steps[0].Bodies[0].Raw)
			}
			if err := compiled.ValidateRequestOutput(ctx, wire, options); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !found {
		t.Fatal("frozen native omission fixture missing")
	}
}
