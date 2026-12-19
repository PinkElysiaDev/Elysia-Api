package routing

import (
	"slices"

	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/storage"
)

type sourceKeys struct {
	keys             []storage.SourceAPIKey
	strategy         string
	hasKeyPool       bool
	cacheSynthesis   bool
	baseURL          string
	protocolStrategy string
	endpoints        []config.ProtocolEndpointRef
}

// Sources indexes current source credentials and enabled protocols once for
// routing and health probes. A model row's historical address and key are never used as fallback.
type Sources struct {
	byID map[string]sourceKeys
}

func IndexSources(sources []storage.ModelSource) Sources {
	index := Sources{byID: make(map[string]sourceKeys, len(sources))}
	for _, source := range sources {
		source.Normalize()
		endpoints := make([]config.ProtocolEndpointRef, 0, len(source.Protocols))
		for _, entry := range source.Protocols {
			protoID, _ := storage.ProtocolIDFromPlatform(entry.Platform)
			endpoints = append(endpoints, config.ProtocolEndpointRef{
				Platform:   entry.Platform,
				ProtocolID: protoID,
				BaseURL:    source.EffectiveBaseURL(entry.Platform),
			})
		}
		index.byID[source.ID] = sourceKeys{
			keys:             source.EffectiveKeys(),
			hasKeyPool:       len(source.APIKeys) > 0,
			strategy:         string(source.KeyStrategy),
			baseURL:          source.BaseURL,
			cacheSynthesis:   source.CacheSynthesis,
			protocolStrategy: string(source.EffectiveProtocolStrategy()),
			endpoints:        endpoints,
		}
	}
	return index
}

func hasAnyEndpointBaseURL(endpoints []config.ProtocolEndpointRef) bool {
	for _, ep := range endpoints {
		if ep.BaseURL != "" {
			return true
		}
	}
	return false
}

// Resolve checks source/key permissions, not health: unhealthy models still need
// to be probed. Route assembly separately filters disabled/unavailable models.
func (s Sources) Resolve(model storage.Model) (config.ModelRef, bool) {
	meta, ok := s.byID[model.SourceID]
	if !ok || (meta.baseURL == "" && !hasAnyEndpointBaseURL(meta.endpoints)) || (meta.hasKeyPool && len(meta.keys) == 0) {
		return config.ModelRef{}, false
	}
	baseURL := meta.baseURL
	if baseURL == "" && len(meta.endpoints) > 0 {
		baseURL = meta.endpoints[0].BaseURL
	}
	ref := config.ModelRef{
		ID:                model.ID,
		Name:              model.Name,
		Platform:          model.Platform,
		SourceID:          model.SourceID,
		VisionCapable:     model.VisionCapable,
		ToolsCapable:      model.ToolsCapable,
		BaseURL:           baseURL,
		CacheSynthesis:    meta.cacheSynthesis,
		ProtocolStrategy:  meta.protocolStrategy,
		ProtocolEndpoints: slices.Clone(meta.endpoints),
	}
	if len(meta.keys) > 0 {
		permitted := make([]string, 0, len(meta.keys))
		credentials := make([]config.KeyCredentialRef, 0, len(meta.keys))
		for _, key := range meta.keys {
			if key.KeyAllowsModel(model.ID) {
				permitted = append(permitted, key.Value)
				credentials = append(credentials, config.KeyCredentialRef{
					Value:     key.Value,
					Protocols: slices.Clone(key.Protocols),
				})
			}
		}
		if len(permitted) == 0 {
			return config.ModelRef{}, false
		}
		ref.APIKey = permitted[0]
		ref.APIKeys = permitted
		ref.KeyCredentials = credentials
		ref.KeyStrategy = meta.strategy
	}
	return ref, true
}
