//go:build conversion_supplement

package builtin

import (
	"strings"
	"testing"

	p "github.com/elysia-api/backend/protocol"
)

type supplementExpressionProbe struct {
	Name       string      `json:"name"`
	Owner      string      `json:"owner"`
	Direction  p.Direction `json:"direction"`
	Input      string      `json:"input"`
	Prefix     string      `json:"prefix,omitempty"`
	HTTPStatus string      `json:"httpStatus,omitempty"`
}

type supplementExpressionRun struct {
	Probe   supplementExpressionProbe `json:"probe"`
	Outcome supplementResult          `json:"outcome"`
}

func supplementExpressionProbes(t *testing.T) []supplementExpressionProbe {
	const request = `{"schemaVersion":2,"model":"m","content":[{"kind":"message","role":"user","children":[{"kind":"text","payload":"probe"}]}]}`
	const response = `{"schemaVersion":2,"model":"m","id":"probe","content":[]}`
	type variant struct{ name, fields, status string }
	output := []variant{
		{name: "unsupported-keyword", fields: `{"kind":"json-schema","enforcement":"required","dialect":"json-schema","schema":{"type":"object","properties":{"mode":{"type":"string","const":"a"}}},"name":"probe"}`},
		{name: "preferred-schema", fields: `{"kind":"json-schema","enforcement":"preferred","dialect":"json-schema","schema":{"type":"object"}}`},
		{name: "name", fields: `{"kind":"json-schema","enforcement":"required","dialect":"json-schema","schema":{"type":"object"},"name":"bad name"}`},
		{name: "description", fields: `{"kind":"json-schema","enforcement":"required","dialect":"json-schema","schema":{"type":"object"},"description":"probe"}`},
		{name: "scalar-schema", fields: `{"kind":"json-schema","enforcement":"required","dialect":"json-schema","schema":{"type":"string"},"name":"probe"}`},
		{name: "json-object", fields: `{"kind":"json-object","enforcement":"required"}`},
		{name: "arbitrary-json", fields: `{"kind":"json","enforcement":"required"}`},
	}
	failures := []variant{
		{name: "shape", fields: `false`},
		{name: "category-null", fields: `{"message":"probe","category":null}`},
		{name: "category-boolean", fields: `{"message":"probe","category":false}`},
		{name: "category-unknown", fields: `{"message":"probe","category":"probe-unknown"}`},
		{name: "provider-type", fields: `{"message":"probe","category":"server","providerType":"probe-unknown"}`},
		{name: "code", fields: `{"message":"probe","category":"server","code":"probe"}`},
		{name: "param", fields: `{"message":"probe","category":"server","param":"probe"}`},
		{name: "details", fields: `{"message":"probe","category":"server","details":{"probe":true}}`},
		{name: "http-status", fields: `{"message":"probe","category":"server"}`, status: `"invalid"`},
	}
	var cases []supplementExpressionProbe
	for _, owner := range []string{p.PresetAnthropicID, p.PresetGeminiID, p.PresetChatCompletionsID, p.PresetResponsesID} {
		for _, fixture := range output {
			value := supplementMerge(t, fixture.fields, `{"version":1}`)
			cases = append(cases, supplementExpressionProbe{Name: "constraint/" + fixture.name, Owner: owner, Direction: p.EncodeRequest,
				Input: supplementMerge(t, request, `{"parameters":{"outputConstraint":`+value+`}}`)})
		}
		for _, fixture := range failures {
			cases = append(cases, supplementExpressionProbe{Name: "failure/" + fixture.name, Owner: owner, Direction: p.EncodeResponse, HTTPStatus: fixture.status,
				Input: supplementMerge(t, response, `{"error":`+fixture.fields+`}`)})
		}
	}
	const chatDocument = `{"id":"chatcmpl-probe","object":"chat.completion","model":"m","created":1,"choices":[{"index":0,"message":{"role":"assistant","content":"probe"},"finish_reason":"stop"}]}`
	const chatChunk = `{"id":"chatcmpl-probe","object":"chat.completion.chunk","model":"m","created":1,"choices":[]}`
	const chatStart = `{"id":"chatcmpl-probe","object":"chat.completion.chunk","model":"m","created":1,"choices":[{"index":0,"delta":{"role":"assistant","content":"probe"},"finish_reason":null}]}`
	for _, fixture := range []variant{
		{name: "null", fields: `{"prompt_tokens":null,"completion_tokens":0}`},
		{name: "negative", fields: `{"prompt_tokens":-1,"completion_tokens":0}`},
		{name: "overflow-total", fields: `{"prompt_tokens":9223372036854775807,"completion_tokens":1}`},
		{name: "cache-write-conflict", fields: `{"prompt_tokens":5,"completion_tokens":1,"cache_write_tokens":1,"prompt_tokens_details":{"cached_creation_tokens":2}}`},
		{name: "cache-creation-conflict", fields: `{"prompt_tokens":5,"completion_tokens":1,"cached_creation_tokens":1,"prompt_tokens_details":{"cached_creation_tokens":2}}`},
		{name: "cache-hit-conflict", fields: `{"prompt_tokens":5,"completion_tokens":1,"prompt_cache_hit_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}`},
		{name: "cache-miss-conflict", fields: `{"prompt_tokens":5,"completion_tokens":1,"prompt_cache_miss_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}`},
		{name: "cache-creation-over-miss", fields: `{"prompt_tokens":5,"completion_tokens":1,"prompt_cache_hit_tokens":4,"cache_write_tokens":2}`},
	} {
		fields := `{"usage":` + fixture.fields + `}`
		cases = append(cases,
			supplementExpressionProbe{Name: "usage/document/" + fixture.name, Owner: p.PresetChatCompletionsID, Direction: p.DecodeResponse, Input: supplementMerge(t, chatDocument, fields)},
			supplementExpressionProbe{Name: "usage/event/" + fixture.name, Owner: p.PresetChatCompletionsID, Direction: p.DecodeEvent, Input: supplementMerge(t, chatChunk, fields), Prefix: chatStart})
	}
	return cases
}

func supplementRunExpressionProbes(t *testing.T, h corpusHarness, mark func(string, p.CorpusObservation), want *conversionSupplement) []supplementExpressionRun {
	t.Helper()
	var runs []supplementExpressionRun
	fixtures := supplementExpressionProbes(t)
	if want != nil && len(want.ExpressionRuns) != len(fixtures) {
		t.Fatalf("expression probes: got %d, want %d", len(fixtures), len(want.ExpressionRuns))
	}
	branches := make(map[string]bool)
	for index, fixture := range fixtures {
		compiled := h.compiled[fixture.Owner]
		value := supplementParse(t, fixture.Input)
		options := h.options(corpusCase{Scope: p.Scope{Model: "m"}})
		if fixture.HTTPStatus != "" {
			options.Values = p.Object{"httpStatus": supplementParse(t, fixture.HTTPStatus)}
		}
		outcome := supplementObserveResult("direction", options, func(opts p.EvaluationContext) error {
			if fixture.Prefix != "" {
				_, issues := compiled.Execute(h.ctx, fixture.Direction, supplementParse(t, fixture.Prefix), opts)
				if len(issues) != 0 {
					return &p.ConversionError{Issues: issues, CandidateOnly: true}
				}
			}
			_, issues := compiled.Execute(h.ctx, fixture.Direction, value, opts)
			if len(issues) != 0 {
				return &p.ConversionError{Issues: issues}
			}
			return nil
		})
		if len(outcome.Step.Issues) > 0 && !outcome.Step.CandidateOnly {
			mark("expression-probe/"+fixture.Owner+"/"+fixture.Name, outcome.Observation)
			for _, reject := range outcome.Observation.Rejections {
				if strings.HasPrefix(reject.Source, "/mapping/expressions/") {
					branches[reject.Owner+reject.Source] = true
				}
			}
		}
		run := supplementExpressionRun{Probe: fixture, Outcome: outcome}
		if want != nil && supplementJSON(run) != supplementJSON(want.ExpressionRuns[index]) {
			t.Errorf("%s/%s: expression probe changed:\ngot  %s\nwant %s", fixture.Owner, fixture.Name, corpusSummary(run), corpusSummary(want.ExpressionRuns[index]))
		}
		runs = append(runs, run)
	}
	if len(branches) < 24 {
		t.Errorf("expression probes did not execute expected source branches: %d", len(branches))
	}
	t.Logf("derived expression probes: %d attempts, %d distinct mapped expression branches executed", len(runs), len(branches))
	return runs
}
