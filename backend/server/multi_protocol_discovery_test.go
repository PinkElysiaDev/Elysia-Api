package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/elysia-api/backend/storage"
)

func TestMultiProtocolDiscoveryPerKeyAndDeduplication(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var openAIHits atomic.Int32
	var anthropicHits atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("x-api-key") != "" {
			anthropicHits.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4"},{"id":"shared-model"}],"has_more":false}`))
			return
		}
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			openAIHits.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"shared-model"}]}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()

	s := newRefreshTestServer(t)
	source := storage.ModelSource{
		ID:              "relay-multi",
		Name:            "Relay Multi",
		BaseURL:         upstream.URL,
		Enabled:         true,
		AutoFetchModels: true,
		Protocols: []storage.SourceProtocol{
			{Platform: "custom:openai-chat-completions"},
			{Platform: "custom:openai-responses"},
			{Platform: "custom:anthropic-messages"},
		},
		APIKeys: []storage.SourceAPIKey{
			{Value: "sk-openai", Note: "openai-only", Protocols: []string{"custom:openai-chat-completions", "custom:openai-responses"}},
			{Value: "sk-claude", Note: "claude-only", Protocols: []string{"custom:anthropic-messages"}},
		},
	}
	if err := s.validateSourceProtocol(&source); err != nil {
		t.Fatalf("validateSourceProtocol failed: %v", err)
	}
	if err := s.saveSource(ctx, source); err != nil {
		t.Fatalf("saveSource failed: %v", err)
	}

	summary, err := s.refreshSourceByID(ctx, source.ID)
	if err != nil {
		t.Fatalf("refreshSourceByID failed: %v", err)
	}
	if summary.Count != 3 || len(summary.Warnings) != 0 {
		t.Fatalf("expected 3 merged models with no warnings, got %+v", summary)
	}
	// Key #1 has both openai-chat-completions and openai-responses pointing at the exact same
	// GET /v1/models + Bearer auth, so the response cache must coalesce them into 1 HTTP call.
	if got := openAIHits.Load(); got != 1 {
		t.Fatalf("expected deduplicated 1 OpenAI models request, got %d", got)
	}
	if got := anthropicHits.Load(); got != 1 {
		t.Fatalf("expected 1 Anthropic models request, got %d", got)
	}

	reloaded, found, err := s.findSourceByID(ctx, source.ID)
	if err != nil || !found {
		t.Fatalf("reload source: found=%v err=%v", found, err)
	}
	if !slices.Equal(reloaded.APIKeys[0].FetchedModels, []string{"gpt-4o", "shared-model"}) {
		t.Fatalf("unexpected openai key fetchedModels: %+v", reloaded.APIKeys[0].FetchedModels)
	}
	if !slices.Equal(reloaded.APIKeys[1].FetchedModels, []string{"claude-sonnet-4", "shared-model"}) {
		t.Fatalf("unexpected anthropic key fetchedModels: %+v", reloaded.APIKeys[1].FetchedModels)
	}
}

func TestMultiFetchEndpointsVerbatimURLAndPartialSuccessWarning(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/custom/verbatim-models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"model-from-verbatim"}]}`))
		case "/broken/v1/models":
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	s := newRefreshTestServer(t)
	source := storage.ModelSource{
		ID:              "multi-fetch",
		Name:            "Multi Fetch",
		BaseURL:         upstream.URL,
		Enabled:         true,
		AutoFetchModels: true,
		Protocols: []storage.SourceProtocol{
			{Platform: "custom:openai-chat-completions"},
		},
		FetchEndpoints: []storage.SourceFetchEndpoint{
			{ID: "ok-verbatim", Platform: "custom:openai-chat-completions", URL: upstream.URL + "/custom/verbatim-models/", Enabled: true, Note: "exact"},
			{ID: "bad-target", Platform: "custom:openai-chat-completions", URL: upstream.URL + "/broken", Enabled: true, Note: "mirror-down"},
		},
		APIKeys: []storage.SourceAPIKey{{Value: "sk-key"}},
	}
	if err := s.validateSourceProtocol(&source); err != nil {
		t.Fatalf("validateSourceProtocol failed: %v", err)
	}
	if err := s.saveSource(ctx, source); err != nil {
		t.Fatalf("saveSource failed: %v", err)
	}

	summary, err := s.refreshSourceSync(ctx, source.ID)
	if err != nil {
		t.Fatalf("partial success must merge instead of failing whole refresh, got err=%v", err)
	}
	if summary.Count != 1 {
		t.Fatalf("expected 1 merged model, got %+v", summary)
	}
	if len(summary.Warnings) == 0 {
		t.Fatalf("expected warning for failed fetch target, got %+v", summary)
	}
	state := s.sourceRefreshStateOf(source.ID)
	if len(state.LastWarnings) == 0 || len(state.LastTargets) != 2 {
		t.Fatalf("expected refreshState to retain warnings and 2 target outcomes, got %+v", state)
	}
	models, err := s.store.ListModels(ctx)
	if err != nil || len(models) != 1 || models[0].ID != "model-from-verbatim" {
		t.Fatalf("expected model-from-verbatim persisted, got %+v err=%v", models, err)
	}
}

func TestValidateSourceProtocolRejectsUnknownKeyProtocol(t *testing.T) {
	s := newRefreshTestServer(t)
	source := storage.ModelSource{
		ID:      "invalid-key-proto",
		Name:    "Invalid",
		BaseURL: "https://api.example.com",
		Protocols: []storage.SourceProtocol{
			{Platform: "custom:openai-chat-completions"},
		},
		APIKeys: []storage.SourceAPIKey{
			{Value: "sk-1", Protocols: []string{"custom:anthropic-messages"}},
		},
	}
	if err := s.validateSourceProtocol(&source); err == nil {
		t.Fatal("expected error when key references a protocol not enabled on the source")
	}
}

func TestMultiProtocolDiscoveryCoalescesSharedCredentialAcrossProtocolScopedKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var openAIHits atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openAIHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat"},{"id":"deepseek-reasoner"}]}`))
	}))
	defer upstream.Close()

	s := newRefreshTestServer(t)
	source := storage.ModelSource{
		ID:              "deepseek-shared-key",
		Name:            "DeepSeek Shared Key",
		BaseURL:         upstream.URL,
		Enabled:         true,
		AutoFetchModels: true,
		Protocols: []storage.SourceProtocol{
			{Platform: "custom:openai-chat-completions"},
			{Platform: "custom:openai-responses"},
		},
		// Per-protocol UI emits one key entry per protocol row even when the user
		// reuses the same API key across protocols.
		APIKeys: []storage.SourceAPIKey{
			{Value: "sk-shared", Note: "chat", Protocols: []string{"custom:openai-chat-completions"}},
			{Value: "sk-shared", Note: "responses", Protocols: []string{"custom:openai-responses"}},
		},
	}
	if err := s.validateSourceProtocol(&source); err != nil {
		t.Fatalf("validateSourceProtocol failed: %v", err)
	}
	if err := s.saveSource(ctx, source); err != nil {
		t.Fatalf("saveSource failed: %v", err)
	}

	summary, err := s.refreshSourceByID(ctx, source.ID)
	if err != nil {
		t.Fatalf("refreshSourceByID failed: %v", err)
	}
	if summary.Count != 2 || len(summary.Warnings) != 0 {
		t.Fatalf("expected 2 merged models with no warnings, got %+v", summary)
	}
	if got := openAIHits.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced HTTP request for identical credential across protocols, got %d", got)
	}
	reloaded, found, err := s.findSourceByID(ctx, source.ID)
	if err != nil || !found {
		t.Fatalf("reload source: found=%v err=%v", found, err)
	}
	for i, key := range reloaded.APIKeys {
		if !slices.Equal(key.FetchedModels, []string{"deepseek-chat", "deepseek-reasoner"}) {
			t.Fatalf("key #%d fetchedModels mismatch: %+v", i, key.FetchedModels)
		}
	}
}
