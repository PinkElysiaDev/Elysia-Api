//go:build conversion_supplement

package builtin

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	p "github.com/elysia-api/backend/protocol"
)

const (
	supplementPath   = "testdata/conversion-corpus-supplement-v1.json.gz"
	frozenCorpusHash = "e1fb7677ce635a3509456e65789f53344b679b7c763200056d245ebaaec3e72a"
)

type supplementSite struct {
	Owner     string      `json:"owner"`
	Pointer   string      `json:"pointer"`
	Kind      string      `json:"kind"`
	Direction p.Direction `json:"direction,omitempty"`
	Operation string      `json:"operation,omitempty"`
	ID        string      `json:"id,omitempty"`
	Scope     string      `json:"scope,omitempty"`
	Index     int         `json:"index,omitempty"`
}

func (site supplementSite) key() string { return site.Owner + "/mapping" + site.Pointer }

type supplementPhase struct {
	Mode        string              `json:"mode,omitempty"`
	Target      string              `json:"target,omitempty"`
	Stage       string              `json:"stage"`
	Failed      bool                `json:"failed,omitempty"`
	Observation p.CorpusObservation `json:"observation"`
}

type supplementCounts struct {
	Case   string            `json:"case"`
	Phases []supplementPhase `json:"phases"`
}

type supplementResult struct {
	Step        corpusStep          `json:"step"`
	Observation p.CorpusObservation `json:"observation"`
}

type supplementEffect struct {
	Site       supplementSite          `json:"site"`
	Input      string                  `json:"input"`
	Isolated   supplementResult        `json:"isolated"`
	Direction  supplementResult        `json:"direction"`
	Entry      supplementResult        `json:"entry"`
	Reach      string                  `json:"reach"`
	Boundary   *supplementStepBoundary `json:"stepBoundary,omitempty"`
	SameRuleID []string                `json:"sameRuleId,omitempty"`
}

type supplementStepBoundary struct {
	Limit        int              `json:"limit"`
	Exact        supplementResult `json:"exact"`
	Over         supplementResult `json:"over"`
	PassingInput string           `json:"passingInput"`
	PassingLimit int              `json:"passingLimit"`
	PassingExact supplementResult `json:"passingExact"`
	PassingOver  supplementResult `json:"passingOver"`
}

type supplementExpression struct {
	Site      supplementSite `json:"site"`
	Collision []string       `json:"diagnosticCollision,omitempty"`
	Witness   string         `json:"witness,omitempty"`
}

type conversionSupplement struct {
	Version          int                        `json:"version"`
	Baseline         string                     `json:"baseline"`
	Compiler         string                     `json:"compiler"`
	GoVersion        string                     `json:"goVersion"`
	CorpusSHA256     string                     `json:"corpusSHA256"`
	Configuration    corpusConfig               `json:"configuration"`
	Definitions      map[string]string          `json:"definitions"`
	Effects          []supplementEffect         `json:"effects"`
	Expressions      []supplementExpression     `json:"expressions"`
	ExpressionRuns   []supplementExpressionRun  `json:"expressionRuns"`
	Controls         []supplementSite           `json:"controlDiagnostics"`
	Counts           []supplementCounts         `json:"counts"`
	SemanticBoundary supplementSemanticBoundary `json:"semanticBoundary"`
}

type supplementSemanticBoundary struct {
	Input  string           `json:"input"`
	Limits p.Limits         `json:"limits"`
	Exact  supplementResult `json:"exact"`
	Over   supplementResult `json:"over"`
}

func TestGenerateConversionSupplement(t *testing.T) {
	output := os.Getenv("ELYSIA_FREEZE_CONVERSION_SUPPLEMENT")
	if output == "" {
		t.Skip("read-only by default; see testdata/conversion-corpus.en.md")
	}
	supplementRequireBaseline(t)
	corpus := supplementReadFrozenCorpus(t)
	supplement := runConversionSupplement(t, corpus, nil)
	if t.Failed() {
		t.Fatal("refusing to freeze an incomplete effect oracle")
	}
	file, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	writer, err := gzip.NewWriterLevel(file, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	encodeErr := encoder.Encode(supplement)
	closeErr := writer.Close()
	if encodeErr != nil || closeErr != nil {
		t.Fatalf("write supplement: %v / %v", encodeErr, closeErr)
	}
	t.Logf("frozen supplement to %s", output)
}

func TestConversionSupplementReplay(t *testing.T) {
	corpus := supplementReadFrozenCorpus(t)
	file, err := os.Open(supplementPath)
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
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	var want conversionSupplement
	if err := decoder.Decode(&want); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		t.Fatalf("supplement trailer: %v", err)
	}
	if want.Version != 1 || want.Baseline != corpus.Baseline || want.CorpusSHA256 != frozenCorpusHash || want.GoVersion != corpus.GoVersion || want.Compiler != corpus.Compiler || want.Configuration != corpus.Config || !maps.Equal(want.Definitions, corpus.Definitions) {
		t.Fatal("invalid supplement provenance")
	}
	runConversionSupplement(t, corpus, &want)
}

func supplementReadFrozenCorpus(t *testing.T) conversionCorpus {
	t.Helper()
	raw, err := os.ReadFile(corpusPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("frozen conversion corpus not present; skipping local oracle test")
	}
	if err != nil {
		t.Fatal(err)
	}
	if hash := fmt.Sprintf("%x", sha256.Sum256(raw)); hash != frozenCorpusHash {
		t.Fatalf("v1 changed: %s", hash)
	}
	return readConversionCorpus(t)
}

func supplementRequireBaseline(t *testing.T) {
	t.Helper()
	git := func(args ...string) string {
		t.Helper()
		result, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, result)
		}
		return strings.ReplaceAll(string(result), "\r\n", "\n")
	}
	if revision := strings.TrimSpace(git("rev-parse", "HEAD")); revision != corpusBaseline || runtime.Version() != "go1.27.3" || runtime.GOOS != "windows" || runtime.GOARCH != "amd64" || p.CompilerVersion != "2.0.0-dev.173" {
		t.Fatalf("supplement freeze needs %s, Windows amd64 Go 1.27.3 and compiler dev.173; got %s %s/%s %s %s", corpusBaseline, revision, runtime.GOOS, runtime.GOARCH, runtime.Version(), p.CompilerVersion)
	}
	const root = "?? backend/protocol/builtin/"
	for _, status := range strings.Split(strings.TrimSpace(git("status", "--porcelain=v1", "--untracked-files=all")), "\n") {
		switch status {
		case "", root + "conversion_corpus_test.go", root + "conversion_corpus_cases_test.go", root + "conversion_corpus_generator_test.go",
			root + "conversion_corpus_coverage_test.go", root + "conversion_corpus_differential_test.go", root + "conversion_supplement_test.go",
			root + "conversion_supplement_cases_test.go", root + "conversion_supplement_inventory_test.go", root + "conversion_supplement_expressions_test.go", root + "testdata/conversion-corpus-v1.json.gz",
			root + "testdata/conversion-supplement-overlay/main.go", root + "testdata/conversion-supplement-overlay/protocol.txt":
		default:
			t.Fatalf("refusing to freeze from modified baseline: %s", status)
		}
	}
}

func runConversionSupplement(t *testing.T, corpus conversionCorpus, want *conversionSupplement) conversionSupplement {
	t.Helper()
	harness := newCorpusHarness(t, corpus.Config)
	result := conversionSupplement{Version: 1, Baseline: corpus.Baseline, Compiler: corpus.Compiler, GoVersion: corpus.GoVersion,
		CorpusSHA256: frozenCorpusHash, Configuration: corpus.Config, Definitions: corpus.Definitions}
	witnesses := make(map[string]string)
	mark := func(id string, observation p.CorpusObservation) {
		for _, reject := range observation.Rejections {
			key := reject.Owner + reject.Source
			if _, exists := witnesses[key]; !exists {
				witnesses[key] = id
			}
		}
	}
	if want != nil && len(want.Counts) != len(corpus.Records) {
		t.Fatalf("meter records: got %d, want %d", len(want.Counts), len(corpus.Records))
	}
	nonzeroSteps, failureSteps, bufferChecks := 0, 0, 0
	meterDomains := make(map[string]int)
	for index, record := range corpus.Records {
		id := record.Case.Owner + "/" + record.Case.Name
		counts, runs := supplementObserveCase(harness, id, record.Case)
		if supplementJSON(runs) != supplementJSON(record.Runs) {
			t.Errorf("%s: observed execution did not reproduce the v1 transcript", id)
		}
		for phase, observed := range counts.Phases {
			mark(id+"/"+observed.Mode+"/"+observed.Target+"/"+observed.Stage+"#"+strconv.Itoa(phase), observed.Observation)
			bufferChecks += observed.Observation.EvaluationBufferChecks
			for _, meter := range observed.Observation.Meters {
				meterDomains[meter.Domain]++
			}
			if observed.Observation.Steps > 0 {
				nonzeroSteps++
				if observed.Failed {
					failureSteps++
				}
			}
		}
		if want != nil {
			supplementCompareCounts(t, counts, want.Counts[index])
		}
		result.Counts = append(result.Counts, counts)
	}
	if nonzeroSteps == 0 || failureSteps == 0 || bufferChecks == 0 || meterDomains["semantic.generated"] == 0 || meterDomains["mapping_output"] == 0 || meterDomains["stream.prospective"] == 0 || meterDomains["stream.committed"] == 0 {
		t.Errorf("missing evaluator evidence: charged phases=%d, charged failures=%d, meters=%v", nonzeroSteps, failureSteps, meterDomains)
	}
	t.Logf("v1 charges: %d phases, %d failures, %d evaluator buffer checks; meter calls: %v", nonzeroSteps, failureSteps, bufferChecks, meterDomains)
	result.ExpressionRuns = supplementRunExpressionProbes(t, harness, mark, want)
	result.Effects, result.Expressions, result.Controls = supplementInventory(t, corpus, harness, mark, witnesses, want)
	result.SemanticBoundary = supplementCheckSemanticBoundary(t, harness, want)
	if want != nil {
		if supplementJSON(result.Expressions) != supplementJSON(want.Expressions) || supplementJSON(result.Controls) != supplementJSON(want.Controls) {
			t.Error("expression attribution, collisions, or control diagnostic inventory changed")
		}
	}
	return result
}

func supplementCheckSemanticBoundary(t *testing.T, h corpusHarness, want *conversionSupplement) supplementSemanticBoundary {
	t.Helper()
	const input = `{"schemaVersion":2,"model":"m","content":[{"kind":"message","role":"user","children":[{"kind":"text","payload":"edge\u0026\ud83d\ude00"}]}]}`
	var request p.Request
	if err := supplementParse(t, input).Decode(&request); err != nil {
		t.Fatal(err)
	}
	measure := func(stage string, limits p.Limits) supplementResult {
		return supplementObserveResult(stage, h.options(corpusCase{}), func(p.EvaluationContext) error {
			return p.CorpusProbeSemanticMeter(&request, limits)
		})
	}
	limits := h.config.Limits
	if want != nil {
		limits = want.SemanticBoundary.Limits
	} else {
		meters := measure("typed-probe", limits).Observation.Meters
		if len(meters) != 1 || meters[0].Domain != "semantic.generated" || meters[0].Bytes < 2 {
			t.Fatalf("no complete generated semantic measurement: %v", meters)
		}
		limits.BufferBytes = meters[0].Bytes
	}
	boundary := supplementSemanticBoundary{Input: input, Limits: limits, Exact: measure("typed-bytes-exact", limits)}
	below := limits
	below.BufferBytes--
	boundary.Over = measure("typed-bytes-over", below)
	exact := boundary.Exact.Observation.Meters
	if len(exact) != 1 || exact[0].Domain != "semantic.generated" || exact[0].Bytes != limits.BufferBytes || exact[0].Nodes < 1 || exact[0].Depth < 1 || boundary.Exact.Step.Error != "" || len(boundary.Exact.Step.Issues) != 0 {
		t.Errorf("successful typed byte boundary missing: %s", corpusSummary(boundary.Exact))
	}
	over := boundary.Over.Observation.Meters
	if failure := boundary.Over.Step.Resource; failure == nil || failure.Domain != "semantic" || failure.Metric != "bytes" || failure.Limit != below.BufferBytes || failure.Observed != limits.BufferBytes || len(over) != 2 || over[0].Domain != "semantic.generated" || over[1].Domain != "semantic.reflective" || over[1].Bytes != failure.Observed {
		t.Errorf("typed byte +1 did not preserve fallback observation: %s", corpusSummary(boundary.Over))
	}
	if want != nil && supplementJSON(boundary) != supplementJSON(want.SemanticBoundary) {
		t.Errorf("typed semantic byte boundary changed:\ngot  %s\nwant %s", corpusSummary(boundary), corpusSummary(want.SemanticBoundary))
	}
	return boundary
}

func supplementObserveCase(h corpusHarness, id string, fixture corpusCase) (supplementCounts, []corpusRun) {
	counts := supplementCounts{Case: id}
	var runs []corpusRun
	tail := p.CorpusObserve(func() {
		corpusBoundaryObserver = func(mode, target, stage string, failed bool) {
			counts.Phases = append(counts.Phases, supplementPhase{Mode: mode, Target: target, Stage: stage, Failed: failed, Observation: p.CorpusTakeObservation()})
		}
		defer func() { corpusBoundaryObserver = nil }()
		runs = h.run(fixture)
	})
	counts.Phases = append(counts.Phases, supplementPhase{Stage: "case_tail", Observation: tail})
	return counts, runs
}

func supplementCompareCounts(t *testing.T, got, want supplementCounts) {
	t.Helper()
	if got.Case != want.Case || len(got.Phases) != len(want.Phases) {
		t.Errorf("%s: got %d phases; want %s with %d phases", got.Case, len(got.Phases), want.Case, len(want.Phases))
		return
	}
	for index, phase := range got.Phases {
		if expected := want.Phases[index]; supplementJSON(phase) != supplementJSON(expected) {
			t.Errorf("%s phase %d (%s/%s/%s):\ngot  %s\nwant %s", got.Case, index, phase.Mode, phase.Target, phase.Stage, corpusSummary(phase), corpusSummary(expected))
			return
		}
	}
}
