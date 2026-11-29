//go:build conversion_supplement

package builtin

import (
	"encoding/json"
	"strings"
	"testing"

	p "github.com/elysia-api/backend/protocol"
)

func supplementEffectInput(t *testing.T, site supplementSite, effect map[string]any) string {
	t.Helper()
	const (
		foreign  = `{"name":"probe","location":"item","codec":"probe-foreign","sourceCodec":"probe-foreign","path":"/probe","value":true}`
		text     = `{"kind":"text","payload":"probe"}`
		message  = `{"kind":"message","role":"assistant","children":[` + text + `]}`
		toolCall = `{"kind":"tool_call","name":"probe","callId":"call_probe","input":{"kind":"json","value":{}}}`
		format   = `{"version":1,"kind":"json-object","enforcement":"required"}`
	)
	var fragment string
	ownerNode := func(node string) string {
		if site.Direction == p.EncodeEvent {
			return `{"item":` + node + `}`
		}
		return `{"content":[` + node + `]}`
	}
	usage := func(key, value string) string {
		body := `{"usage":{"` + key + `":` + value + `}}`
		if strings.HasPrefix(site.ID, "response-usage-") || strings.HasSuffix(site.ID, "-response") {
			return `{"type":"response.finished","response":` + supplementResponseSnapshot(t, body) + `}`
		}
		if site.Direction == p.EncodeEvent {
			return supplementMerge(t, body, `{"type":"usage.updated"}`)
		}
		return body
	}
	if when, ok := effect["when"].(map[string]any); ok && when["op"] == "exists" {
		if pointer := supplementInputRead(when["source"]); strings.HasPrefix(pointer, "/parameters/") {
			value := json.RawMessage(`true`)
			if site.ID == "count-output-constraint" {
				value = json.RawMessage(format)
			}
			parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
			for index := len(parts) - 1; index >= 0; index-- {
				key := strings.NewReplacer("~1", "/", "~0", "~").Replace(parts[index])
				value = json.RawMessage(supplementJSON(map[string]json.RawMessage{key: value}))
			}
			fragment = string(value)
		}
	}
	if fragment == "" {
		switch site.ID {
		case "terminal-reason":
			return `{"type":"message_stop"}`
		case "execution-iterations-message-start":
			return `{"type":"message_start","message":{"id":"msg_probe","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0,"iterations":[]}}}`
		case "execution-iterations-message-delta":
			return `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1,"iterations":[]}}`
		case "candidate-count":
			switch {
			case site.Direction == p.EncodeRequest:
				fragment = `{"parameters":{"n":2}}`
			case site.Owner == p.PresetChatCompletionsID:
				return `{"model":"m","messages":[{"role":"user","content":"probe"}],"n":2}`
			case site.Operation != "":
				return `{"generateContentRequest":{"model":"models/m","contents":[{"role":"user","parts":[{"text":"probe"}]}],"generationConfig":{"candidateCount":2}}}`
			default:
				return `{"contents":[{"role":"user","parts":[{"text":"probe"}]}],"generationConfig":{"candidateCount":2}}`
			}
		case "count-model":
			return `{"generateContentRequest":{"model":"models/other","contents":[{"role":"user","parts":[{"text":"probe"}]}]}}`
		case "input-counter-range":
			return `{"candidates":[{"content":{"role":"model","parts":[{"text":"probe"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":-1}}`
		case "invalid-request-metadata":
			fragment = `{"parameters":{"metadata":{"probe":false}}}`
		case "invalid-request-user":
			fragment = `{"parameters":{"user":false}}`
		case "request-resource-mapping", "request-resources":
			fragment = `{"resources":[{"kind":"file","id":"probe","scope":{"provider":"probe","account":"probe","model":"m"}}]}`
		case "response-storage-effective":
			fragment = `{"clientOutput":{"responsesStorage":{"effective":true}}}`
		case "unprojected-context-truncation":
			fragment = `{"parameters":{"contextTruncation":"auto"}}`
		case "unresolved-reasoning-controls":
			fragment = `{"reasoning":{"budget":1024}}`
		case "legacy-effort-conflict":
			fragment = `{"reasoning":{"effort":"low","effortScope":"generation"},"parameters":{"reasoning_effort":"high"}}`
		case "reasoning-level-or-budget":
			fragment = `{"reasoning":{"effort":"low","effortScope":"reasoning","budget":1024}}`
		case "history-rejection":
			fragment = `{"reasoning":{"historyRetention":"all"}}`
		case "unmapped-parameters":
			fragment = `{"parameters":{"probe_unknown":true}}`
		case "assistant-layout-required":
			fragment = ownerNode(toolCall)
		case "assistant-history-layout":
			fragment = ownerNode(text)
		case "system-layout-required":
			fragment = ownerNode(`{"kind":"message","role":"developer","children":[` + text + `]}`)
		case "system-container-required":
			fragment = ownerNode(`{"kind":"message","role":"system","id":"system_probe","children":[` + text + `]}`)
		case "response-layout-required":
			fragment = `{"content":[` + message + `,` + message + `]}`
		case "reasoning-shape-target":
			node := `{"kind":"reasoning","reasoningForm":"summary","children":[` + text + `]}`
			fragment = ownerNode(`{"kind":"message","role":"assistant","children":[` + node + `]}`)
		case "image-detail-target":
			fragment = ownerNode(`{"kind":"image","payload":{"uri":"https://example.invalid/probe.png","mime":"image/png","detail":"high"}}`)
		case "media-kind-requires-mime":
			node := `{"kind":"image","payload":{"uri":"https://example.invalid/probe.png"}}`
			if site.Direction == p.EncodeResponse {
				node = `{"kind":"message","role":"assistant","children":[` + node + `]}`
			}
			fragment = ownerNode(node)
		case "request-node-identity":
			fragment = ownerNode(`{"kind":"message","role":"user","id":"msg_probe","children":[` + text + `]}`)
		case "request-child-order":
			fragment = ownerNode(`{"kind":"message","role":"assistant","children":[` + toolCall + `,` + text + `]}`)
		case "tool-call-envelope":
			fragment = ownerNode(`{"kind":"message","role":"assistant","children":[{"kind":"tool_call","id":"item_probe","name":"probe","callId":"call_probe","input":{"kind":"json","value":{}}}]}`)
		case "response-output-layout":
			fragment = ownerNode(`{"kind":"message","role":"assistant","children":[` + toolCall + `]}`)
		case "metadata-target":
			fragment = ownerNode(`{"kind":"message","role":"assistant","metadata":[` + foreign + `],"children":[` + text + `]}`)
		case "response-metadata-owner":
			fragment = `{"metadata":[` + foreign + `]}`
		case "node-extension-target":
			fragment = ownerNode(`{"kind":"message","role":"assistant","attributes":{"wire:probe":{}},"children":[` + text + `]}`)
		case "response-field-owner", "response-attribute-mapping":
			key := "probe_unknown"
			if site.ID == "response-field-owner" {
				key = "wire:probe"
			}
			fragment = `{"attributes":{"` + key + `":{}}}`
			if site.Direction == p.EncodeEvent {
				fragment = `{"type":"response.finished","response":` + supplementResponseSnapshot(t, fragment) + `}`
			}
		case "instructions-shape-target":
			fragment = ownerNode(`{"kind":"message","role":"system","id":"unrepresentable","native":{"source":{"path":"/instructions","protocol":{"family":"openai_responses","wireVersion":"v2"},"direction":"decode_request"},"value":"probe"},"children":[` + text + `]}`)
		case "reasoning-collection-projection":
			fragment = `{"type":"item.delta","collection":"summary","parentId":"reasoning_probe","delta":"probe"}`
		case "usage-attribution-target", "response-usage-attribution-target":
			fragment = usage("attribution", `{"items":{},"requestFields":{}}`)
		case "usage-cacheBilling-target", "response-usage-cacheBilling-target":
			fragment = usage("cacheBilling", `{}`)
		case "usage-details-target", "response-usage-details-target":
			fragment = usage("details", `{"probe_unknown":{"count":1,"origin":"observed"}}`)
		case "execution-speed-position", "execution-speed-position-response", "usage-executionSpeed-target", "usage-executionSpeed-target-response":
			fragment = usage("executionSpeed", `"fast"`)
		case "usage-executions-target", "usage-executions-target-response":
			fragment = usage("executions", `[]`)
		case "execution-ledger-relation":
			const count = `{"count":0,"origin":"observed"}`
			fragment = usage("executions", `[{"purpose":"sampling","topLevelRelation":"excluded","input":`+count+`,"output":`+count+`,"cacheRead":`+count+`,"cacheCreation":`+count+`}]`)
		case "cache-creation-counter":
			fragment = usage("cacheCreation", `{"count":1,"origin":"observed"}`)
		case "output-constraint-owner":
			providerBody := map[string]string{
				p.PresetAnthropicID:       `"wire:claude":{"output_config":{"format":{}}}`,
				p.PresetGeminiID:          `"wire:gemini":{"generationConfig":{"responseSchema":{},"responseMimeType":"application/json"}}`,
				p.PresetChatCompletionsID: `"wire:openai_chat":{"response_format":{}}`,
				p.PresetResponsesID:       `"wire:openai_responses":{"text":{"format":{}}}`,
			}
			fragment = `{"parameters":{"outputConstraint":` + format + `,` + providerBody[site.Owner] + `}}`
		default:
			t.Fatalf("no derivation for %s/%s (%s)", site.Owner, site.Pointer, site.ID)
		}
	}
	base := `{"schemaVersion":2,"model":"m","id":"probe","content":[]}`
	if site.Direction == p.EncodeRequest {
		base = `{"schemaVersion":2,"model":"m","content":[]}`
	} else if site.Direction == p.EncodeEvent {
		base = `{"schemaVersion":2,"type":"item.started","responseId":"probe","itemId":"item_probe","index":0}`
	}
	return supplementMerge(t, base, fragment)
}

func supplementResponseSnapshot(t *testing.T, fields string) string {
	t.Helper()
	return supplementMerge(t, `{"schemaVersion":2,"id":"probe","model":"m","content":[]}`, fields)
}

func supplementInputRead(value any) string {
	switch read := value.(type) {
	case string:
		return strings.TrimPrefix(read, "$input")
	case map[string]any:
		if read["op"] == "read" && (read["from"] == nil || read["from"] == "input") {
			pointer, _ := read["path"].(string)
			return pointer
		}
	}
	return ""
}

func supplementMerge(t *testing.T, base, fragment string) string {
	t.Helper()
	var document, patch map[string]json.RawMessage
	if err := json.Unmarshal([]byte(base), &document); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(fragment), &patch); err != nil {
		t.Fatalf("invalid fragment %q: %v", fragment, err)
	}
	for key, value := range patch {
		document[key] = value
	}
	return supplementJSON(document)
}

func supplementJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}
