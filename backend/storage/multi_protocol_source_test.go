package storage

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/elysia-api/backend/protocol"
)

func TestMultiProtocolSourceRoundTripAndBindings(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "multi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	source := ModelSource{
		ID:               "deepseek",
		Name:             "DeepSeek Multi",
		BaseURL:          "https://api.deepseek.com",
		Enabled:          true,
		AutoFetchModels:  true,
		ProtocolStrategy: ProtocolStrategyNativeFirst,
		Protocols: []SourceProtocol{
			{Platform: "custom:openai-chat-completions"},
			{Platform: "custom:anthropic-messages", BaseURL: "https://api.deepseek.com/anthropic"},
		},
		FetchEndpoints: []SourceFetchEndpoint{
			{ID: "f1", Platform: "custom:openai-chat-completions", URL: "https://api.deepseek.com/custom/models/", Enabled: true, Note: "verbatim"},
			{ID: "f2", Platform: "custom:anthropic-messages", URL: "https://api.deepseek.com/anthropic", Enabled: true},
		},
		APIKeys: []SourceAPIKey{
			{Value: "sk-openai", Note: "openai", Protocols: []string{"custom:openai-chat-completions"}},
			{Value: "sk-all", Note: "all"},
		},
		KeyStrategy: KeyStrategyPriority,
	}

	bOpenAI := ProtocolBinding{
		Kind:       "source",
		SourceID:   source.ID,
		ProtocolID: "openai-chat-completions",
		Binding:    protocol.Binding{ProtocolID: "openai-chat-completions", RevisionHash: "rev-o"},
	}
	bAnthropic := ProtocolBinding{
		Kind:       "source",
		SourceID:   source.ID,
		ProtocolID: "anthropic-messages",
		Binding:    protocol.Binding{ProtocolID: "anthropic-messages", RevisionHash: "rev-a"},
		Conversion: &protocol.ConversionSelection{PolicyID: "pol-a", RevisionHash: "pol-rev"},
	}

	if err := store.SaveBoundSource(t.Context(), BoundSourceUpdate{
		Source:   source,
		Bindings: []ProtocolBinding{bOpenAI, bAnthropic},
		IsCreate: true,
	}); err != nil {
		t.Fatal(err)
	}

	loadedSources, err := store.ListSources(t.Context())
	if err != nil || len(loadedSources) != 1 {
		t.Fatalf("list sources: len=%d err=%v", len(loadedSources), err)
	}
	got := loadedSources[0]
	if got.Platform != "custom:openai-chat-completions" {
		t.Fatalf("primary platform mismatch: %q", got.Platform)
	}
	if len(got.Protocols) != 2 || got.EffectiveBaseURL("custom:anthropic-messages") != "https://api.deepseek.com/anthropic" {
		t.Fatalf("unexpected protocols: %+v", got.Protocols)
	}
	if got.EffectiveBaseURL("custom:openai-chat-completions") != "https://api.deepseek.com" {
		t.Fatalf("unexpected default baseUrl: %q", got.EffectiveBaseURL("custom:openai-chat-completions"))
	}
	if len(got.FetchEndpoints) != 2 || got.FetchEndpoints[0].URL != "https://api.deepseek.com/custom/models/" {
		t.Fatalf("trailing slash must be preserved in FetchEndpoints: %+v", got.FetchEndpoints)
	}
	if !got.APIKeys[0].KeyAllowsProtocol("custom:openai-chat-completions") || got.APIKeys[0].KeyAllowsProtocol("custom:anthropic-messages") {
		t.Fatalf("unexpected key[0] protocol restriction: %+v", got.APIKeys[0].Protocols)
	}
	if !got.APIKeys[1].KeyAllowsProtocol("custom:anthropic-messages") {
		t.Fatalf("empty key protocols must allow all enabled protocols")
	}

	bindings, err := store.ListProtocolBindings(t.Context())
	if err != nil || len(bindings) != 2 {
		t.Fatalf("expected 2 source bindings, got %d err=%v", len(bindings), err)
	}

	// Editing one protocol binding via SaveManagedProtocolBindings must not clobber the other protocol on the source.
	bAnthropic.Conversion = &protocol.ConversionSelection{PolicyID: "pol-a2", RevisionHash: "pol-rev2"}
	if err := store.SaveManagedProtocolBindings(t.Context(), bAnthropic.Key(), []ProtocolBinding{bAnthropic}); err != nil {
		t.Fatal(err)
	}
	afterManagedSources, err := store.ListSources(t.Context())
	if err != nil || len(afterManagedSources[0].Protocols) != 2 {
		t.Fatalf("SaveManagedProtocolBindings clobbered source protocols: %+v err=%v", afterManagedSources[0].Protocols, err)
	}

	// Removing openai-chat-completions from the source deletes its stale binding while keeping anthropic-messages.
	got.Protocols = []SourceProtocol{{Platform: "custom:anthropic-messages", BaseURL: "https://api.deepseek.com/anthropic"}}
	if err := store.SaveBoundSource(t.Context(), BoundSourceUpdate{
		Source:   got,
		Bindings: []ProtocolBinding{bAnthropic},
	}); err != nil {
		t.Fatal(err)
	}
	afterRemoval, err := store.ListProtocolBindings(t.Context())
	if err != nil || len(afterRemoval) != 1 || afterRemoval[0].ProtocolID != "anthropic-messages" || afterRemoval[0].Conversion == nil || afterRemoval[0].Conversion.PolicyID != "pol-a2" {
		t.Fatalf("expected only anthropic binding with preserved conversion, got %+v err=%v", afterRemoval, err)
	}
}

func TestArchiveProtocolRewritesMultiProtocolSource(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := store.db.ExecContext(t.Context(), `INSERT INTO protocol_drafts(protocol_id, content_hash, definition, updated_at) VALUES('legacy-proto', 'h1', '{}', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	source := ModelSource{
		ID:              "s1",
		Name:            "Mixed",
		BaseURL:         "https://relay.example.com",
		Enabled:         true,
		AutoFetchModels: true,
		Protocols: []SourceProtocol{
			{Platform: "custom:legacy-proto"},
			{Platform: "custom:anthropic-messages"},
		},
		FetchEndpoints: []SourceFetchEndpoint{
			{ID: "f1", Platform: "custom:legacy-proto", URL: "https://relay.example.com/legacy", Enabled: true},
			{ID: "f2", Platform: "custom:anthropic-messages", URL: "https://relay.example.com", Enabled: true},
		},
		APIKeys: []SourceAPIKey{
			{Value: "sk-1", Protocols: []string{"custom:legacy-proto", "custom:anthropic-messages"}},
		},
	}
	bLegacy := ProtocolBinding{Kind: "source", SourceID: "s1", ProtocolID: "legacy-proto", Binding: protocol.Binding{ProtocolID: "legacy-proto", RevisionHash: "h1"}}
	bKeep := ProtocolBinding{Kind: "source", SourceID: "s1", ProtocolID: "anthropic-messages", Binding: protocol.Binding{ProtocolID: "anthropic-messages", RevisionHash: "h2"}}
	if err := store.SaveBoundSource(t.Context(), BoundSourceUpdate{Source: source, Bindings: []ProtocolBinding{bLegacy, bKeep}, IsCreate: true}); err != nil {
		t.Fatal(err)
	}

	baseline, err := store.ProtocolUpgradeBaseline(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveProtocol(t.Context(), "legacy-proto", baseline, "", nil); err != nil {
		t.Fatal(err)
	}
	sources, err := store.ListSources(t.Context())
	if err != nil || len(sources) != 1 {
		t.Fatalf("list sources: %v", err)
	}
	got := sources[0]
	if len(got.Protocols) != 1 || got.Protocols[0].Platform != "custom:anthropic-messages" {
		t.Fatalf("expected legacy protocol removed while keeping anthropic, got %+v", got.Protocols)
	}
	if len(got.FetchEndpoints) != 1 || got.FetchEndpoints[0].Platform != "custom:anthropic-messages" {
		t.Fatalf("expected legacy fetch endpoint removed, got %+v", got.FetchEndpoints)
	}
	if !slices.Equal(got.APIKeys[0].Protocols, []string{"custom:anthropic-messages"}) {
		t.Fatalf("expected legacy protocol removed from key protocols, got %+v", got.APIKeys[0].Protocols)
	}
	if !got.AutoFetchModels {
		t.Fatalf("source still has active protocol so AutoFetchModels should remain enabled")
	}
	bindings, err := store.ListProtocolBindings(t.Context())
	if err != nil || len(bindings) != 1 || bindings[0].ProtocolID != "anthropic-messages" {
		t.Fatalf("expected only anthropic binding remaining, got %+v err=%v", bindings, err)
	}
}
