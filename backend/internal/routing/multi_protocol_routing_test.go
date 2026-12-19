package routing

import (
	"testing"

	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

func TestExpandProtocolAndKeysNativeFirstAndKeyIsolation(t *testing.T) {
	source := storage.ModelSource{
		ID:               "relay",
		Name:             "Relay",
		BaseURL:          "https://api.deepseek.com",
		Enabled:          true,
		AutoFetchModels:  true,
		KeyStrategy:      storage.KeyStrategyPriority,
		ProtocolStrategy: storage.ProtocolStrategyNativeFirst,
		Protocols: []storage.SourceProtocol{
			{Platform: "custom:openai-chat-completions"},
			{Platform: "custom:openai-responses"},
			{Platform: "custom:anthropic-messages", BaseURL: "https://api.deepseek.com/anthropic"},
		},
		APIKeys: []storage.SourceAPIKey{
			{
				Value:         "sk-openai",
				Protocols:     []string{"custom:openai-chat-completions", "custom:openai-responses"},
				FetchedModels: []string{"gpt-only", "shared"},
			},
			{
				Value:         "sk-claude",
				Protocols:     []string{"custom:anthropic-messages"},
				FetchedModels: []string{"claude-only", "shared"},
			},
		},
	}

	idx := IndexSources([]storage.ModelSource{source})
	sched := &Scheduler{}

	t.Run("shared model prefers native protocol with matching key and override baseUrl", func(t *testing.T) {
		ref, ok := idx.Resolve(storage.Model{ID: "shared", Name: "shared", SourceID: "relay"})
		if !ok {
			t.Fatal("expected shared model resolved")
		}
		expanded := sched.ExpandProtocolAndKeys([]config.ModelRef{ref}, "anthropic-messages", nil)
		if len(expanded) != 3 {
			t.Fatalf("expected 3 candidates, got %d: %+v", len(expanded), expanded)
		}
		if expanded[0].ProtocolID != "anthropic-messages" || expanded[0].APIKey != "sk-claude" || expanded[0].BaseURL != "https://api.deepseek.com/anthropic" {
			t.Fatalf("expected anthropic native first with sk-claude and override baseUrl, got %+v", expanded[0])
		}
		if expanded[1].ProtocolID != "openai-chat-completions" || expanded[1].APIKey != "sk-openai" || expanded[1].BaseURL != "https://api.deepseek.com" {
			t.Fatalf("expected openai-chat second with sk-openai, got %+v", expanded[1])
		}
		if expanded[2].ProtocolID != "openai-responses" || expanded[2].APIKey != "sk-openai" {
			t.Fatalf("expected openai-responses third with sk-openai, got %+v", expanded[2])
		}
	})

	t.Run("model owned by one key only uses that key's protocols", func(t *testing.T) {
		ref, ok := idx.Resolve(storage.Model{ID: "claude-only", Name: "claude-only", SourceID: "relay"})
		if !ok {
			t.Fatal("expected claude-only resolved")
		}
		expanded := sched.ExpandProtocolAndKeys([]config.ModelRef{ref}, "openai-chat-completions", nil)
		if len(expanded) != 1 || expanded[0].ProtocolID != "anthropic-messages" || expanded[0].APIKey != "sk-claude" {
			t.Fatalf("claude-only must only expand to anthropic-messages with sk-claude, got %+v", expanded)
		}
	})

	t.Run("priority strategy strictly respects configured protocol order", func(t *testing.T) {
		prioritySource := source
		prioritySource.ProtocolStrategy = storage.ProtocolStrategyPriority
		pIdx := IndexSources([]storage.ModelSource{prioritySource})
		ref, ok := pIdx.Resolve(storage.Model{ID: "shared", Name: "shared", SourceID: "relay"})
		if !ok {
			t.Fatal("expected shared resolved")
		}
		expanded := sched.ExpandProtocolAndKeys([]config.ModelRef{ref}, "anthropic-messages", nil)
		if len(expanded) != 3 || expanded[0].ProtocolID != "openai-chat-completions" {
			t.Fatalf("priority strategy must keep openai-chat-completions first even for anthropic ingress, got %+v", expanded)
		}
	})

	t.Run("model-level binding override locks single protocol", func(t *testing.T) {
		ref, ok := idx.Resolve(storage.Model{ID: "shared", Name: "shared", SourceID: "relay"})
		if !ok {
			t.Fatal("expected shared resolved")
		}
		bindings := []storage.ProtocolBinding{{
			Kind:     "model",
			SourceID: "relay",
			ModelID:  "shared",
			Binding:  protocol.Binding{ProtocolID: "openai-responses"},
		}}
		expanded := sched.ExpandProtocolAndKeys([]config.ModelRef{ref}, "anthropic-messages", bindings)
		if len(expanded) != 1 || expanded[0].ProtocolID != "openai-responses" || expanded[0].APIKey != "sk-openai" {
			t.Fatalf("model override must lock to openai-responses, got %+v", expanded)
		}
	})
}
