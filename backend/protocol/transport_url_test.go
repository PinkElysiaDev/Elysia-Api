package protocol

import (
	"context"
	"testing"
)

func TestResolveTargetURLTrailingSlashRule(t *testing.T) {
	opModels := Operation{
		Method: "GET",
		Path:   "/v1/models",
		Query:  map[string]string{"limit": "20"},
		Auth:   Credential{Location: "header", Name: "Authorization", Prefix: "Bearer "},
	}
	opGemini := Operation{
		Method: "POST",
		Path:   "/v1beta/models/{model}:generateContent",
		Auth:   Credential{Location: "query", Name: "key"},
	}

	cases := []struct {
		name      string
		baseURL   string
		operation Operation
		params    map[string]string
		wantURL   string
		wantErr   bool
	}{
		{
			name:      "standard base appends operation path",
			baseURL:   "https://api.deepseek.com",
			operation: opModels,
			wantURL:   "https://api.deepseek.com/v1/models",
		},
		{
			name:      "standard prefixed base appends operation path",
			baseURL:   "https://api.deepseek.com/anthropic",
			operation: Operation{Method: "POST", Path: "/v1/messages"},
			wantURL:   "https://api.deepseek.com/anthropic/v1/messages",
		},
		{
			name:      "trailing slash uses verbatim path and strips marker slash",
			baseURL:   "https://relay.example.com/custom/models/",
			operation: opModels,
			wantURL:   "https://relay.example.com/custom/models",
		},
		{
			name:      "root trailing slash skips operation path and keeps root slash",
			baseURL:   "https://relay.example.com/",
			operation: opModels,
			wantURL:   "https://relay.example.com/",
		},
		{
			name:      "parameterized path expands without trailing slash",
			baseURL:   "https://generativelanguage.googleapis.com",
			operation: opGemini,
			params:    map[string]string{"model": "gemini-2.5-pro"},
			wantURL:   "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:generateContent",
		},
		{
			name:      "trailing slash skips parameterized operation path",
			baseURL:   "https://proxy.example.com/exact/generate/",
			operation: opGemini,
			wantURL:   "https://proxy.example.com/exact/generate",
		},
		{
			name:      "rejects embedded credentials",
			baseURL:   "https://user:pass@relay.example.com/models/",
			operation: opModels,
			wantErr:   true,
		},
		{
			name:      "rejects non-http scheme",
			baseURL:   "file:///etc/passwd/",
			operation: opModels,
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveTargetURL(tc.baseURL, tc.operation, tc.params)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.String() != tc.wantURL {
				t.Fatalf("got %q, want %q", got.String(), tc.wantURL)
			}
		})
	}

	// Verify BuildHTTPRequest still injects operation query and auth headers on verbatim URLs.
	req, err := BuildHTTPRequest(context.Background(), "https://relay.example.com/custom/models/", "sk-test", opModels, nil, nil)
	if err != nil {
		t.Fatalf("BuildHTTPRequest failed: %v", err)
	}
	if req.URL.String() != "https://relay.example.com/custom/models?limit=20" {
		t.Fatalf("unexpected request URL: %q", req.URL.String())
	}
	if req.Header.Get("Authorization") != "Bearer sk-test" {
		t.Fatalf("missing auth header: %q", req.Header.Get("Authorization"))
	}
}
