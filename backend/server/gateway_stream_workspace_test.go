package server

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"

	"github.com/elysia-api/backend/protocol"
)

func emitFailureEvent(ctx context.Context, c *app.RequestContext, plan *gatewayResponsePlan, options protocol.EvaluationContext, emit func(protocol.Value) error, cause error) error {
	return emitEncodedFailure(c, func(errorValue protocol.Value) ([]protocol.Value, error) {
		failure := protocol.Event{SchemaVersion: plan.ingress.CoreVersion(), Type: protocol.OperationFailed, Error: errorValue}
		return plan.ingress.EncodeFrames(ctx, failure, options)
	}, emit, cause)
}

func TestGatewayStreamExpandedFramePreservesSequenceConflict(t *testing.T) {
	document := sourceStreamPackage(t)
	document.Mapping.Directions[protocol.DecodeEvent].Program.Fields["sequence"] = protocol.Expression{Op: "read", From: "input", Path: "/sequence"}
	compiled := compileSourceStreamPackage(t, document)
	conversion, err := protocol.CompileConversion(protocol.ConversionPolicy{SchemaVersion: protocol.ConversionPolicySchemaVersion, ID: "buffer-text", Rules: []protocol.ConversionRule{{ID: "wait-text", Enabled: true, Phase: protocol.ConversionEvent, Action: "buffer_node", Match: protocol.ConversionMatch{NodeKind: protocol.TextNode}}}})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := protocol.NewEventReplay(compiled.Target(protocol.EncodeEvent, protocol.Scope{}), protocol.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Release()
	state := protocol.NewConversionEventState(conversion, protocol.ConversionContext{})
	defer state.Release()
	// If the reused sequence is silently deduplicated, reaching delivery must
	// fail this test for the right reason rather than panic on an unused writer.
	unexpectedDelivery := errors.New("conflicting projected events reached delivery")
	stream := &gatewayStream{ctx: t.Context(), replay: replay, candidate: gatewayCandidate{conversion: conversion}, plan: &gatewayResponsePlan{ingress: compiled}, deliveryFailure: unexpectedDelivery, eventState: state}
	options := protocol.EvaluationContext{State: protocol.NewEvaluationState()}
	defer options.State.Release()
	header, err := compiled.DecodeFrame(t.Context(), mustProtocolValue(t, `{"type":"response.started","responseId":"r","sequence":0}`), options)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := replay.Consume(header.Events[0]); err != nil || !accepted {
		t.Fatal("response opening was rejected", accepted, err)
	}
	for index, raw := range []string{
		`{"type":"item.started","responseId":"r","itemId":"i","item":{"kind":"text"},"sequence":7}`,
		`{"type":"item.delta","responseId":"r","itemId":"i","delta":"must not disappear","sequence":8}`,
		`{"type":"item.finished","responseId":"r","itemId":"i","sequence":9}`,
	} {
		value, err := protocol.ParseValue([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		frame, err := compiled.DecodeFrame(t.Context(), value, options)
		if err != nil || len(frame.Events) != 1 {
			t.Fatal("source frame did not decode to one sequenced event", frame, err)
		}
		if index == 1 {
			// Wire lifecycle is valid. Model a post-decode projection that reuses
			// an earlier sequence: target semantic replay must detect the conflict.
			frame.Events[0].Sequence = mustProtocolValue(t, "7")
		}
		err = stream.consumeSourceFrame(frame, []int{0}, nil)
		if index < 2 {
			if err != nil || !state.Buffered {
				t.Fatal("event escaped the buffering conversion", index, err)
			}
			continue
		}
		// The finishing frame releases three projected members. The first two
		// reuse sequence 7 but differ semantically: using the finishing frame's
		// single wire digest for both would incorrectly discard the text delta.
		var conflict *protocol.ConversionError
		if !errors.As(err, &conflict) || !strings.Contains(err.Error(), "sequence number was reused with different event content") {
			t.Fatal("expanded frame hid a reused-sequence conflict", err)
		}
	}
}

func TestGatewayStreamWorkspaceReleasesFailedFrame(t *testing.T) {
	document := sourceStreamPackage(t)
	encoder := document.Mapping.Directions[protocol.EncodeEvent]
	encoder.State = map[string]protocol.ProtocolStateSlot{"prior": {
		Schema: protocol.ValueSchema{Type: protocol.StringType}, Initial: protocol.StringValue("empty"),
		Update: protocol.Expression{Op: "read", Path: "/itemId"},
	}}
	encoder.Program.Fields["prior"] = protocol.Expression{Op: "read", From: "state", Path: "/prior"}
	document.Mapping.Directions[protocol.EncodeEvent] = encoder
	compiled := compileSourceStreamPackage(t, document)
	for _, size := range []int{2, 64} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			ctx, trace := protocol.ObserveMaterialization(t.Context())
			limits := compiled.ResourceLimits()
			replay, err := protocol.NewEventReplay(compiled.Target(protocol.EncodeEvent, protocol.Scope{}), limits)
			if err != nil {
				t.Fatal(err)
			}
			defer replay.Release()
			state := protocol.NewEvaluationState()
			defer state.Release()
			events := protocol.NewConversionEventState(nil, protocol.ConversionContext{})
			defer events.Release()
			wire, err := compiled.NewWireStreamValidation(protocol.Scope{})
			if err != nil {
				t.Fatal(err)
			}
			defer wire.Release()
			writes := 0
			stream := &gatewayStream{ctx: ctx, limits: limits, replay: replay, finalValidation: wire, eventState: events,
				plan: &gatewayResponsePlan{ingress: compiled}, options: protocol.EvaluationContext{State: state},
				writeFrame: func(protocol.Value) error { writes++; return errors.New("failed frame reached delivery") }}
			frame := &protocol.EventFrame{Events: make([]protocol.Event, size)}
			accepted := make([]int, size)
			for index := range frame.Events {
				accepted[index] = index
				frame.Events[index] = protocol.Event{SchemaVersion: protocol.ProtocolCoreVersion, Source: compiled.Identity(), Type: protocol.ItemStarted,
					ItemID: protocol.StringValue(strconv.Itoa(index)), Item: &protocol.Node{Kind: protocol.TextNode, Payload: protocol.StringValue("payload must be released")}}
			}
			frame.Events[size-1] = frame.Events[0]
			var rejected *protocol.ConversionError
			err = stream.consumeSourceFrame(frame, accepted, nil)
			if !errors.As(err, &rejected) || len(rejected.Issues) != 1 || rejected.Issues[0].Code != protocol.InvalidAssociation || !strings.Contains(err.Error(), "item started more than once") {
				t.Fatalf("expected duplicate item failure: %v", err)
			}
			if writes != 0 || trace.DocumentExpressions()[protocol.EncodeEvent].Instructions == 0 {
				t.Fatalf("prefix was not checked privately: writes=%d", writes)
			}
			frames, err := compiled.EncodeFrames(t.Context(), frame.Events[0], stream.options)
			if err != nil || len(frames) != 1 || !strings.Contains(frames[0].JSONString(), `"prior":"empty"`) {
				t.Fatalf("failed prefix retained target state: %v (%v)", frames, err)
			}
		})
	}
}
