//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package transfer contains internal transfer extension contracts.
package transfer

import (
	"context"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/afteragent"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type transferMessageContextKey struct{}

const (
	syntheticCompletionExtensionKey = "trpc_agent.transfer.synthetic_completion"
	handoffKey                      = "internal.transfer.completed"
)

// A handoff links only invocations that ended by transferring control.
type handoff struct {
	targetID    string
	replacement *model.Response
	failed      bool
	next        *handoff
}

// RecordHandoff links the source to the completed target and any further transfers.
func RecordHandoff(source, target *agent.Invocation) {
	_, failed := target.GetState(afteragent.DeliveryFailed)
	replacement, _ := agent.GetStateValue[*model.Response](target, afteragent.PendingReplacement)
	next, _ := agent.GetStateValue[*handoff](target, handoffKey)
	source.SetState(handoffKey, &handoff{
		targetID: target.InvocationID, replacement: replacement, failed: failed, next: next,
	})
}

// PropagateSwarmHandoff links the swarm to its starting member only when
// that member ended its invocation by transferring control.
func PropagateSwarmHandoff(root, member *agent.Invocation) {
	if link, _ := agent.GetStateValue[*handoff](member, handoffKey); link != nil {
		RecordHandoff(root, member)
	}
}

// Reply identifies a delivered event and, when OnEvent completed a replacement,
// its original response.
type Reply struct {
	EventID  string
	Original *model.Response

	// A hidden graph snapshot can refer to a reply emitted by one of its nodes.
	ParentID        string
	ResponseID      string
	ChoiceSignature string
}

// FinalResponseEventID follows completed transfers until an agent supplied its
// own reply. An empty entry means that reply superseded the target but was
// filtered or incomplete.
func FinalResponseEventID(source *agent.Invocation, replies map[string]Reply) string {
	if _, failed := source.GetState(afteragent.DeliveryFailed); failed {
		return ""
	}
	if _, pending := source.GetState(afteragent.PendingReplacement); pending {
		return ""
	}
	link, _ := agent.GetStateValue[*handoff](source, handoffKey)
	for ; link != nil; link = link.next {
		reply, ok := replies[link.targetID]
		// Only the replacement itself can supersede the draft, even if OnEvent returns a new event.
		if link.failed || (link.replacement != nil && reply.Original != link.replacement) {
			return ""
		}
		if ok {
			return reply.EventID
		}
	}
	return ""
}

// ContextWithTransferMessage returns a context carrying the raw transfer message.
func ContextWithTransferMessage(ctx context.Context, message string) context.Context {
	return context.WithValue(ctx, transferMessageContextKey{}, message)
}

// TransferMessageFromContext returns the raw transfer message carried by ctx.
func TransferMessageFromContext(ctx context.Context) (string, bool) {
	message, ok := ctx.Value(transferMessageContextKey{}).(string)
	return message, ok
}

// MarkSyntheticCompletionEvent marks a completion event synthesized by transfer.
func MarkSyntheticCompletionEvent(evt *event.Event) {
	_ = event.SetExtension(evt, syntheticCompletionExtensionKey, true)
}

// IsSyntheticCompletionEvent reports whether transfer synthesized the event.
func IsSyntheticCompletionEvent(evt *event.Event) bool {
	synthetic, ok, err := event.GetExtension[bool](evt, syntheticCompletionExtensionKey)
	return err == nil && ok && synthetic
}

// InvocationCustomizer customizes a transfer target invocation before it runs.
type InvocationCustomizer interface {
	CustomizeTransferInvocation(
		ctx context.Context,
		source *agent.Invocation,
		target *agent.Invocation,
	) error
}

// CompletionObserver observes when a transfer target invocation completes.
type CompletionObserver interface {
	OnTransferComplete(
		ctx context.Context,
		source *agent.Invocation,
		target *agent.Invocation,
		targetEvent *event.Event,
	)
}

// TerminalErrorObserver observes when a transfer target invocation terminates
// with an error.
type TerminalErrorObserver interface {
	OnTransferTerminalError(
		ctx context.Context,
		source *agent.Invocation,
		target *agent.Invocation,
		targetEvent *event.Event,
	)
}
