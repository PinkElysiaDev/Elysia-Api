//go:build conversion_supplement

package builtin

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	p "github.com/elysia-api/backend/protocol"
)

func supplementInventory(t *testing.T, corpus conversionCorpus, h corpusHarness, mark func(string, p.CorpusObservation), witnesses map[string]string, want *conversionSupplement) ([]supplementEffect, []supplementExpression, []supplementSite) {
	t.Helper()
	type siteDefinition struct {
		site supplementSite
		node map[string]any
	}
	var inventory []siteDefinition
	entries, err := packagesFS.ReadDir("packages")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		mapping, owner := corpusMapping(t, entry.Name())
		var document any
		if err := json.Unmarshal(mapping, &document); err != nil {
			t.Fatal(err)
		}
		var sites []corpusReject
		walkCorpusRejects(owner, nil, document, &sites, new([]corpusCase))
		for _, original := range sites {
			pointer := original.Pointer
			parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
			node := supplementNodeAt(t, document, parts)
			site := supplementSite{Owner: owner, Pointer: pointer, Direction: original.Direction, ID: original.Effect}
			site.Scope, _ = node["scope"].(string)
			switch {
			case node["op"] == "reject":
				site.Kind = "expression"
			case original.Effect == "":
				site.Kind = "control-diagnostic"
			default:
				site.Kind = "effect"
				if len(parts) == 7 && parts[0] == "operations" && parts[2] == "countTokens" && parts[3] == "request" && parts[5] == "effects" {
					site.Operation, site.Direction = parts[1], p.Direction(parts[4])
				} else if len(parts) != 4 || parts[0] != "directions" || parts[2] != "effects" {
					t.Fatalf("unhandled authored effect scope: %s", site.key())
				}
				site.Index, err = strconv.Atoi(parts[len(parts)-1])
				if err != nil {
					t.Fatal(err)
				}
			}
			inventory = append(inventory, siteDefinition{site, node})
		}
	}
	if len(inventory) != len(corpus.RejectSites) {
		t.Fatalf("reject inventory changed: got %d sites, v1 had %d", len(inventory), len(corpus.RejectSites))
	}
	old := make(map[string]corpusReject, len(corpus.RejectSites))
	for _, site := range corpus.RejectSites {
		old[site.Owner+"/mapping"+site.Pointer] = site
	}
	var effects []supplementEffect
	var expressions []supplementExpression
	var controls []supplementSite
	main, operation, mainWitnessed, operationWitnessed, newlyWitnessed := 0, 0, 0, 0, 0
	reach := make(map[string]int)
	ruleKey := func(site supplementSite) string { return site.Owner + "/" + string(site.Direction) + "/" + site.ID }
	rules := make(map[string][]string)
	for _, definition := range inventory {
		if site := definition.site; site.Kind == "effect" {
			key := ruleKey(site)
			rules[key] = append(rules[key], site.Pointer)
		}
	}
	for _, definition := range inventory {
		site, node := definition.site, definition.node
		prior, exists := old[site.key()]
		if !exists || prior.Effect != site.ID {
			t.Fatalf("v1 authoring identity changed: %s", site.key())
		}
		switch site.Kind {
		case "effect":
			var expected *supplementEffect
			if want != nil {
				if len(effects) >= len(want.Effects) || want.Effects[len(effects)].Site != site {
					t.Fatalf("effect absent or out of order in frozen supplement: %s", site.key())
				}
				expected = &want.Effects[len(effects)]
			}
			result := supplementRunEffect(t, h, site, node, expected)
			if group := rules[ruleKey(site)]; len(group) > 1 {
				result.SameRuleID = group
			}
			if expected != nil && !slices.Equal(result.SameRuleID, expected.SameRuleID) {
				t.Errorf("%s: rule ID collision group changed", site.key())
			}
			reach[result.Reach]++
			for _, outcome := range []supplementResult{result.Entry, result.Direction, result.Isolated} {
				mark(site.key()+"/"+outcome.Step.Stage, outcome.Observation)
			}
			if site.Operation == "" {
				main++
				if result.Reach != "not-witnessed" {
					mainWitnessed++
					if prior.Witness == "" {
						newlyWitnessed++
					}
				}
			} else {
				operation++
				if result.Reach != "not-witnessed" {
					operationWitnessed++
				}
			}
			effects = append(effects, result)
		case "control-diagnostic":
			controls = append(controls, site)
		}
	}
	if main != 197 || operation != 49 || mainWitnessed != main || operationWitnessed != operation || newlyWitnessed != 132 || want != nil && len(want.Effects) != len(effects) {
		t.Errorf("effect coverage: %d/%d main, %d/%d operation, %d/132 v1 gaps", mainWitnessed, main, operationWitnessed, operation, newlyWitnessed)
	}
	if reach["protocol-entry"] == 0 || reach["isolated-effect"] == 0 {
		t.Errorf("expected both protocol-entry and isolated witnesses, saw %v", reach)
	}
	t.Logf("effect witnesses: %d/%d main (%d previously missing), %d/%d count-token; reach=%v", mainWitnessed, main, newlyWitnessed, operationWitnessed, operation, reach)
	groups := make(map[string][]string)
	signature := func(definition siteDefinition) string {
		return definition.site.Owner + "/" + supplementJSON([]any{definition.node["diagnostic"], definition.node["path"], definition.node["reason"]})
	}
	for _, definition := range inventory {
		if definition.site.Kind == "expression" {
			key := signature(definition)
			groups[key] = append(groups[key], definition.site.Pointer)
		}
	}
	witnessed, collisions := 0, 0
	for _, definition := range inventory {
		site := definition.site
		if site.Kind != "expression" {
			continue
		}
		expression := supplementExpression{Site: site, Witness: witnesses[site.key()]}
		if group := groups[signature(definition)]; len(group) > 1 {
			expression.Collision = group
			collisions++
		}
		if expression.Witness != "" {
			witnessed++
		}
		expressions = append(expressions, expression)
	}
	if len(expressions) != 300 || len(controls) != 98 || witnessed == 0 {
		t.Errorf("incorrect expression/control coverage: %d/%d expressions, %d controls", witnessed, len(expressions), len(controls))
	}
	t.Logf("expression source witnesses: %d/%d, %d share a static diagnostic signature; %d control diagnostic declarations were mislabeled in v1", witnessed, len(expressions), collisions, len(controls))
	return effects, expressions, controls
}

func supplementNodeAt(t *testing.T, document any, parts []string) map[string]any {
	t.Helper()
	for _, part := range parts {
		key := strings.NewReplacer("~1", "/", "~0", "~").Replace(part)
		switch node := document.(type) {
		case map[string]any:
			document = node[key]
		case []any:
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 || index >= len(node) {
				t.Fatalf("invalid array pointer: %v", parts)
			}
			document = node[index]
		default:
			t.Fatalf("invalid object pointer: %v", parts)
		}
	}
	node, ok := document.(map[string]any)
	if !ok {
		t.Fatalf("pointer is not an authored object: %v", parts)
	}
	return node
}

func supplementRunEffect(t *testing.T, h corpusHarness, site supplementSite, node map[string]any, want *supplementEffect) supplementEffect {
	t.Helper()
	compiled := h.compiled[site.Owner]
	if site.Operation != "" {
		var exists bool
		compiled, exists = compiled.TokenCountRequestProtocol(site.Operation)
		if !exists {
			t.Fatalf("compiled counting operation missing: %s", site.key())
		}
	}
	input := supplementEffectInput(t, site, node)
	if want != nil && input != want.Input {
		t.Fatalf("derived input changed since freeze: %s", site.key())
	}
	value := supplementParse(t, input)
	options := func() p.EvaluationContext {
		return h.options(corpusCase{Scope: p.Scope{Provider: "probe", Account: "probe", Model: "m"}})
	}
	source := p.CorpusRejection{Owner: site.Owner, Source: "/mapping" + site.Pointer}
	isolate := func(input p.Value, limit int, stage string) supplementResult {
		return supplementObserveResult(stage, options(), func(opts p.EvaluationContext) error {
			return compiled.CorpusProbeEffect(h.ctx, site.Direction, site.Index, source.Source, site.ID, input, opts, limit)
		})
	}
	result := supplementEffect{Site: site, Input: input, Isolated: isolate(value, 0, "isolated-effect"), Reach: "not-witnessed"}
	if !slices.Equal(result.Isolated.Observation.Rejections, []p.CorpusRejection{source}) || len(result.Isolated.Step.Issues) != 1 || site.Scope != "request_field" && result.Isolated.Step.Issues[0].RuleID != site.ID {
		t.Errorf("%s: no exact authored effect rejection with input %s: %s", site.key(), input, corpusSummary(result.Isolated))
	} else {
		result.Reach = "isolated-effect"
	}
	result.Direction = supplementObserveResult("direction", options(), func(opts p.EvaluationContext) error {
		_, issues := compiled.Execute(h.ctx, site.Direction, value, opts)
		if len(issues) != 0 {
			return &p.ConversionError{Issues: issues}
		}
		return nil
	})
	result.Entry = supplementObserveResult("protocol-entry", options(), func(opts p.EvaluationContext) error {
		return supplementProtocolEntry(t, h, compiled, site, value, opts)
	})
	if result.Reach != "not-witnessed" {
		for _, candidate := range []supplementResult{result.Direction, result.Entry} {
			if slices.Contains(candidate.Observation.Rejections, source) && len(candidate.Step.Issues) != 0 {
				result.Reach = candidate.Step.Stage
			}
		}
	}
	if site.Owner == p.PresetAnthropicID && site.Operation == "" && site.ID == "invalid-request-user" {
		limit := result.Isolated.Observation.Steps
		if want != nil && want.Boundary != nil {
			limit = want.Boundary.Limit
		}
		if limit < 2 {
			t.Fatalf("no charged boundary in %s", site.key())
		}
		passingInput := supplementMerge(t, input, `{"parameters":{"user":"probe"}}`)
		passing := supplementParse(t, passingInput)
		passingLimit := isolate(passing, 0, "steps-control").Observation.Steps
		if want != nil && want.Boundary != nil {
			passingLimit = want.Boundary.PassingLimit
		}
		if passingLimit < 2 {
			t.Fatalf("no successful charged boundary in %s", site.key())
		}
		result.Boundary = &supplementStepBoundary{Limit: limit, Exact: isolate(value, limit, "steps-exact-reject"), Over: isolate(value, limit-1, "steps-over-reject"),
			PassingInput: passingInput, PassingLimit: passingLimit, PassingExact: isolate(passing, passingLimit, "steps-exact-pass"), PassingOver: isolate(passing, passingLimit-1, "steps-over-pass")}
		over := result.Boundary.Over
		if !supplementStepOver(over, limit) || !slices.Contains(result.Boundary.Exact.Observation.Rejections, source) {
			t.Errorf("step boundary did not distinguish exact and +1: %s", corpusSummary(result.Boundary))
		}
		pass := result.Boundary.PassingExact
		if !supplementStepOver(result.Boundary.PassingOver, passingLimit) || len(pass.Step.Issues) != 0 || pass.Step.Error != "" || pass.Observation.Steps != passingLimit || len(pass.Observation.Rejections) != 0 {
			t.Errorf("passing step boundary did not distinguish exact and +1: %s", corpusSummary(result.Boundary))
		}
	}
	if want != nil {
		for _, comparison := range [][2]supplementResult{{result.Isolated, want.Isolated}, {result.Direction, want.Direction}, {result.Entry, want.Entry}} {
			if supplementJSON(comparison[0]) != supplementJSON(comparison[1]) {
				t.Errorf("%s %s:\ngot  %s\nwant %s", site.key(), comparison[0].Step.Stage, corpusSummary(comparison[0]), corpusSummary(comparison[1]))
			}
		}
		if result.Reach != want.Reach || supplementJSON(result.Boundary) != supplementJSON(want.Boundary) {
			t.Errorf("%s: reach or step boundary changed", site.key())
		}
	}
	return result
}

func supplementStepOver(over supplementResult, limit int) bool {
	resource := over.Step.Resource
	return resource != nil && resource.Domain == "evaluation" && resource.Metric == "steps" && resource.Limit == limit-1 && resource.Observed == limit && over.Observation.Steps == limit && len(over.Observation.Rejections) == 0
}

func supplementObserveResult(stage string, options p.EvaluationContext, execute func(p.EvaluationContext) error) supplementResult {
	var result supplementResult
	result.Observation = p.CorpusObserve(func() {
		defer options.State.Release()
		result.Step = *corpusRecordStep(new(corpusRun), stage, options.Diagnostics, execute(options))
	})
	return result
}

func supplementParse(t *testing.T, raw string) p.Value {
	t.Helper()
	value, err := p.ParseValue([]byte(raw))
	if err != nil {
		t.Fatalf("parse probe %s: %v", raw, err)
	}
	return value
}

func supplementProtocolEntry(t *testing.T, h corpusHarness, compiled *p.Compiled, site supplementSite, value p.Value, options p.EvaluationContext) error {
	switch site.Direction {
	case p.DecodeRequest:
		_, err := compiled.DecodeRequestValue(h.ctx, value, options)
		return err
	case p.DecodeResponse:
		_, err := compiled.DecodeResponseValue(h.ctx, value, options)
		return err
	case p.EncodeRequest:
		var request p.Request
		if err := value.Decode(&request); err != nil {
			return err
		}
		options.ClientOutput = request.ClientOutput
		_, err := compiled.EncodeRequestValue(h.ctx, &request, options)
		return err
	case p.EncodeResponse:
		var response p.Response
		if err := value.Decode(&response); err != nil {
			return err
		}
		_, err := compiled.EncodeResponseValue(h.ctx, &response, options)
		return err
	case p.DecodeEvent:
		if site.ID != "execution-iterations-message-start" {
			prefix := supplementParse(t, `{"type":"message_start","message":{"id":"msg_probe","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0}}}`)
			if _, err := compiled.DecodeFrame(h.ctx, prefix, options); err != nil {
				return errors.Join(errors.New("stream setup rejected"), err)
			}
		}
		_, err := compiled.DecodeFrame(h.ctx, value, options)
		return err
	case p.EncodeEvent:
		var event p.Event
		if err := value.Decode(&event); err != nil {
			return err
		}
		_, err := compiled.EncodeFrames(h.ctx, event, options)
		return err
	default:
		t.Fatalf("no protocol entry for %s", site.key())
		return nil
	}
}
