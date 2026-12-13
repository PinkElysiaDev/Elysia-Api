package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMaskSecretTextOverlappingSpans(t *testing.T) {
	for _, test := range []struct {
		text    string
		secrets []string
		want    string
	}{
		{"review-secret-tail", []string{"review-secret", "review-secret-tail"}, "***"},
		{"xabcdefy", []string{"abcd", "cdef"}, "x***y"},
		{"ababa", []string{"aba"}, "***"},
		{"one + two", []string{"", "two", "one"}, "*** + ***"},
	} {
		if got := MaskSecretText(test.text, test.secrets); got != test.want {
			t.Fatalf("got %q, want %q", got, test.want)
		}
	}
}

func TestMaskSecretInputsNestedArraysAndObjects(t *testing.T) {
	raw := json.RawMessage(`{"apiKeys":["sk-secret-1","sk-secret-2"],"credentials":{"primary":"sk-top","backup":["sk-bak",""],"count":2},"max_tokens":100}`)
	masked := string(MaskSecretInputs(raw))
	for _, leaked := range []string{"sk-secret-1", "sk-secret-2", "sk-top", "sk-bak"} {
		if strings.Contains(masked, leaked) {
			t.Fatalf("secret %q leaked in masked output: %s", leaked, masked)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(masked), &parsed); err != nil {
		t.Fatalf("masked output is not valid JSON: %v: %s", err, masked)
	}
	keys, ok := parsed["apiKeys"].([]any)
	if !ok || len(keys) != 2 || keys[0] != "***" || keys[1] != "***" {
		t.Fatalf("apiKeys = %#v, want [*** ***]", parsed["apiKeys"])
	}
	creds, ok := parsed["credentials"].(map[string]any)
	if !ok || creds["primary"] != "***" || creds["count"] != float64(2) {
		t.Fatalf("credentials = %#v", parsed["credentials"])
	}
	backup, ok := creds["backup"].([]any)
	if !ok || len(backup) != 2 || backup[0] != "***" || backup[1] != "" {
		t.Fatalf("credentials.backup = %#v, want [*** \"\"]", creds["backup"])
	}
	if parsed["max_tokens"] != float64(100) {
		t.Fatalf("max_tokens = %#v, want 100", parsed["max_tokens"])
	}
}
