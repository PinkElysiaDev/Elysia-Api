package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/internal/routing"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// --- health_probe.go ---

func (s *Server) probeModelHealth(ctx context.Context, model storage.Model, timeoutSeconds int) healthProbeResult {
	done := s.httpRequests.beginBackground()
	defer done()
	probeCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()
	options, err := generationOperationContext(nil)
	if err != nil {
		return probeUnavailable
	}
	candidate, request, err := s.prepareHealthProbe(probeCtx, model)
	if err != nil {
		s.logEvent("warn").Str("model_name", model.Name).Err(err).Msg("health check: model has no usable probe contract")
		return probeUnavailable
	}
	defer s.protocolUses.acquire(candidate.binding.ProtocolID, candidate.compiled.Hash())()
	_, err = s.collectProtocolGenerationAttempt(probeCtx, candidate, request, nil, nil, options)
	var contract *generationRequestContractError
	if errors.As(err, &contract) {
		s.logEvent("warn").Str("model_name", model.Name).Err(err).Msg("health check: model has no usable probe contract")
		return probeUnavailable
	}
	var failure *gatewayFailure
	if errors.As(err, &failure) && failure.status == http.StatusTooManyRequests {
		return probeUnavailable
	}
	if err != nil {
		return probeUnhealthy
	}
	return probeHealthy
}

func (s *Server) prepareHealthProbe(ctx context.Context, model storage.Model) (gatewayCandidate, *protocol.Request, error) {
	service, err := s.protocolService()
	if err != nil {
		return gatewayCandidate{}, nil, err
	}
	bindings, err := s.store.ListProtocolBindings(ctx)
	if err != nil {
		return gatewayCandidate{}, nil, err
	}
	refs := []config.ModelRef{{
		ID:       model.ID,
		Name:     model.Name,
		SourceID: model.SourceID,
		BaseURL:  model.BaseURL,
		APIKey:   model.APIKey,
		Platform: model.Platform,
	}}
	if source, found, findErr := s.findSourceByID(ctx, model.SourceID); findErr == nil && found {
		if resolved, ok := routing.IndexSources([]storage.ModelSource{source}).Resolve(model); ok {
			if expanded := s.scheduler.ExpandProtocolAndKeys([]config.ModelRef{resolved}, "", bindings); len(expanded) > 0 {
				refs = expanded
			}
		}
	}
	view := service.View()
	var candidate gatewayCandidate
	var failure *protocol.ConversionError
	for _, ref := range refs {
		for _, transport := range []protocol.Transport{protocol.HTTPJSON, protocol.SSE, protocol.NDJSON} {
			cand, candErr := makeGatewayCandidate(view, bindings, ref, transport, "generate")
			if candErr == nil && cand.operation.Kind == "generate" {
				candidate, failure = cand, nil
				break
			}
			if failure == nil {
				candidate, failure = cand, candErr
			}
		}
		if failure == nil && candidate.operation.Kind == "generate" {
			break
		}
	}
	if failure != nil {
		return candidate, nil, failure
	}
	if candidate.operation.Kind != "generate" {
		return candidate, nil, gatewayIssue(candidate.compiled.Identity(), protocol.UnsupportedCapability, "/operations", "background health probes require synchronous generation")
	}
	request, err := prepareHealthProbeRequest(candidate)
	return candidate, request, err
}

func prepareHealthProbeRequest(candidate gatewayCandidate) (*protocol.Request, error) {
	budget, err := protocol.EncodeValue(HealthProbeMaxTokens)
	if err != nil {
		return nil, err
	}
	stream, err := protocol.EncodeValue(candidate.operation.Transport != protocol.HTTPJSON)
	if err != nil {
		return nil, err
	}
	return &protocol.Request{
		SchemaVersion: candidate.compiled.CoreVersion(),
		Source:        protocol.Identity{Family: "elysia-health", WireVersion: "1"},
		Model:         protocol.StringValue(candidate.model.Name),
		Content:       []protocol.Node{{Kind: protocol.MessageNode, Role: protocol.StringValue("user"), Children: []protocol.Node{{Kind: protocol.TextNode, Payload: protocol.StringValue("ping")}}}},
		Parameters:    protocol.Object{"max_output_tokens": budget, "stream": stream},
	}, nil
}
