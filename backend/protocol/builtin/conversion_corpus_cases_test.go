package builtin

import (
	"encoding/json"
	"fmt"
	"strings"

	p "github.com/elysia-api/backend/protocol"
)

const (
	corpusRequestPrefix = `{"model":"m","messages":[{"role":"user","content":`
	corpusRequest       = corpusRequestPrefix + `"hello"}]}`
	corpusWireLimit     = 1024
	corpusCorePrefix    = `{"schemaVersion":2,"source":{},"model":"m","content":[{"kind":"message","role":"user","children":[{"kind":"text","payload":"hello"}]}]`
	corpusChatStart     = `{"id":"r","model":"m","object":"chat.completion.chunk","created":1,"choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}`
	corpusChatDone      = `{"id":"r","model":"m","object":"chat.completion.chunk","created":1,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
)

func corpusSpecialCases(config corpusConfig) []corpusCase {
	chat, responses, anthropic := p.PresetChatCompletionsID, p.PresetResponsesID, p.PresetAnthropicID
	wire := func(name, raw string) corpusCase {
		return corpusCase{Name: name, Owner: chat, Direction: p.DecodeRequest, Input: raw}
	}
	stream := func(name, owner, raw string) corpusCase {
		return corpusCase{Name: name, Owner: owner, Direction: p.DecodeEvent, SSE: true, Sequence: true, Input: raw,
			Scope: p.Scope{Provider: "fixture", Account: "fixture", Model: "m"}}
	}
	fixtures := []corpusCase{
		wire("escape-surrogates-html", corpusRequestPrefix+`"\uD83D\ude00\ud800<&>\u2028\u2029\/\t\n\\\""}]}`),
		wire("duplicate-members", `{"model":"shadow","model":"m","messages":[{"role":"assistant","role":"user","content":"shadow","content":"hello"}],"vendor":{"key":1,"key":2}}`),
		wire("unicode-distinct-and-escaped-equal-members", strings.TrimSuffix(corpusRequest, "}")+`,"vendor":{"é":1,"e\u0301":2,"\u00e9":3,"a/b":4,"a~b":5}}`),
		wire("absence", corpusRequest),
		wire("empty-arrays", strings.TrimSuffix(corpusRequest, "}")+`,"tools":[],"stop":[]}`),
		wire("explicit-null", strings.TrimSuffix(corpusRequest, "}")+`,"tools":null,"stop":null,"stream_options":null}`),
		wire("zero-and-number-spellings", strings.TrimSuffix(corpusRequest, "}")+`,"temperature":-0,"top_p":1.0,"max_completion_tokens":0,"vendor":[1e3,1.0,-0,18446744073709551616,9007199254740993]}`),
		wire("long-escaped-string", ""),
		wire("history-256k-cross", ""),
		wire("truncated-document", strings.TrimSuffix(corpusRequest, "}")),
		wire("malformed-tail", corpusRequest+` {}`),
		wire("schema-rejection", `{"model":"m","messages":[{"role":"not-a-role","content":"hello"}]}`),
		wire("candidate-count-rejection", strings.TrimSuffix(corpusRequest, "}")+`,"n":2}`),
		{Name: "native-scope-edit", Owner: chat, Direction: p.DecodeRequest, Variant: "native-scope-edit", Input: " \n" + strings.TrimSuffix(corpusRequest, "}") + `,"vendor":{"n":1e3,"z":-0,"a":[]}}` + " \t", Scope: p.Scope{Provider: "fixture", Account: "fixture", Model: "m"}},
		{Name: "provider-failure-response", Owner: responses, Direction: p.DecodeResponse, Variant: "response-policy", Input: `{"error":{"type":"rate_limit_error","message":"quota","code":"fixture","param":"model"}}`, Context: map[string]json.RawMessage{"httpStatus": json.RawMessage("429")}},
		{Name: "chat-provider-failure-response", Owner: chat, Direction: p.DecodeResponse, Variant: "response-policy", Input: `{"error":{"type":"rate_limit_error","message":"quota","code":"budget_exhausted","param":"model"}}`, Context: map[string]json.RawMessage{"httpStatus": json.RawMessage("429")}},
		{Name: "malformed-provider-failure", Owner: responses, Direction: p.DecodeResponse, Input: `{"error":{"type":"rate_limit_error","message":null,"code":"fixture"}}`},
		{Name: "chat-usage-null-counter", Owner: chat, Direction: p.DecodeResponse, Input: `{"object":"chat.completion","created":1,"id":"r","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":null,"completion_tokens":1,"total_tokens":1}}`},
		stream("sse-control-empty-and-terminal", chat, ": heartbeat\r\n\r\ndata:\r\n\r\nid: fixture\r\ndata: "+corpusChatStart+"\r\n\r\ndata: "+corpusChatDone+"\r\n\r\ndata: [DONE]\r\n\r\n"),
		stream("sse-incomplete-terminal", chat, "data: "+corpusChatStart+"\n\n"),
		stream("sse-malformed-json-tail", chat, "data: "+corpusChatStart+"\n\ndata: {\n\n"),
		stream("sse-partial-last-record", chat, "data: "+corpusChatStart+"\n\ndata: "+corpusChatDone),
		stream("sse-provider-failed-terminal", chat, "data: "+corpusChatStart+"\n\ndata: {\"error\":{\"type\":\"rate_limit_error\",\"message\":\"quota\",\"code\":null,\"param\":null}}\n\n"),
		stream("sse-anthropic-failed-terminal", anthropic, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n"),
		stream("sse-write-failure", chat, "data: "+corpusChatStart+"\n\ndata: "+corpusChatDone+"\n\ndata: [DONE]\n\n"),
	}
	for index := range fixtures {
		switch fixtures[index].Name {
		case "long-escaped-string", "history-256k-cross":
			fixtures[index].Recipe = fixtures[index].Name
		case "sse-write-failure":
			fixtures[index].Variant = "write-failure"
		}
	}
	for _, boundary := range []struct {
		metric string
		limit  int
	}{
		{"bytes", corpusWireLimit},
		{"tokens-nodes", config.Limits.Nodes},
		{"depth", config.Limits.Depth},
		{"mutation", 2},
		{"state", 2},
	} {
		for _, side := range []string{"exact", "over"} {
			fixture := wire("limit-"+boundary.metric+"-"+side, "")
			fixture.Recipe = "limit-" + boundary.metric + "-" + side
			fixture.Limit = boundary.limit
			switch boundary.metric {
			case "bytes":
				fixture.Variant = "wire-bytes"
			case "mutation", "state":
				fixture.Variant = boundary.metric + "-limit"
			}
			fixtures = append(fixtures, fixture)
		}
	}
	return fixtures
}

func corpusInput(fixture corpusCase, config corpusConfig) string {
	switch fixture.Recipe {
	case "":
		return fixture.Input
	case "long-escaped-string":
		return corpusRequestPrefix + `"` + strings.Repeat(`\u0061\n\\\"\/\uD83D\uDE00`, 4096) + `"}]}`
	case "history-256k-cross":
		return corpusRequestPrefix + `"` + strings.Repeat("history ", (256<<10)/len("history ")) + `"}]}`
	case "limit-bytes-exact":
		return corpusRequest + strings.Repeat(" ", fixture.Limit-len(corpusRequest))
	case "limit-bytes-over":
		return corpusRequest + strings.Repeat(" ", fixture.Limit-len(corpusRequest)+1)
	case "limit-depth-exact", "limit-depth-over":
		depth := config.Limits.Depth - 1
		if strings.HasSuffix(fixture.Recipe, "-over") {
			depth++
		}
		return strings.TrimSuffix(corpusRequest, "}") + `,"vendor":` + strings.Repeat("[", depth) + "null" + strings.Repeat("]", depth) + "}"
	case "limit-tokens-nodes-exact", "limit-tokens-nodes-over":
		prefix := strings.TrimSuffix(corpusRequest, "}") + `,"vendor":[`
		count := config.Limits.Nodes - corpusJSONBody(prefix+`0]}`).Counts.Tokens + 1
		if strings.HasSuffix(fixture.Recipe, "-over") {
			count++
		}
		return prefix + strings.Repeat("0,", count-1) + "0]}"
	default:
		panic("unknown corpus recipe: " + fixture.Recipe)
	}
}

func (h corpusHarness) runAuxiliaryLimit(fixture corpusCase) []corpusRun {
	count := fixture.Limit
	if strings.HasSuffix(fixture.Recipe, "-over") {
		count++
	}
	limits := h.config.Limits
	run := corpusRun{Target: fixture.Owner, Mode: fixture.Variant}
	switch fixture.Variant {
	case "mutation-limit":
		limits.Mutations = fixture.Limit
		original, err := p.ParseValue([]byte(`{"n":0}`))
		if err != nil {
			h.t.Fatal(err)
		}
		mutations := make([]p.Mutation, count)
		for index := range mutations {
			mutations[index] = p.Mutation{Op: p.SetValue, Path: "/n", Value: p.StringValue(fmt.Sprint(index))}
		}
		value, err := p.ApplyMutations(original, mutations, limits)
		step := corpusRecordStep(&run, "native_mutations", nil, err)
		if err == nil {
			step.Bodies = []corpusBody{corpusJSONBody(value.JSONString())}
		}
	case "state-limit":
		limits.StateItems = fixture.Limit
		state, err := p.NewStreamState(limits)
		if err != nil {
			h.t.Fatal(err)
		}
		for index := range count {
			suffix, err := state.TrackText(fmt.Sprint(index), "delta", false)
			step := corpusRecordStep(&run, "stream_state_item", nil, err)
			if err != nil {
				break
			}
			step.Bodies = []corpusBody{h.semanticBody(suffix)}
		}
	}
	return []corpusRun{run}
}
