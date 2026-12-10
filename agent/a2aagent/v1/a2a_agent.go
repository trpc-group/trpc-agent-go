//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package a2aagent adapts a remote A2A Protocol v1.0 agent to the agent.Agent
// interface.
//
// An A2AAgent discovers the remote endpoint from an Agent Card, selects
// blocking or streaming message delivery, and converts A2A messages, task
// updates, artifacts, and tool calls to trpc-agent-go events. When it is used
// with a Runner, the Runner's session service remains responsible for local
// conversation history.
//
// This package handles message delivery only. Use trpc-a2a-go/v2/client
// directly for the retained task control plane, including lookup, listing,
// cancellation, resubscription, and push configuration.
//
// The /v1 import-path suffix identifies the A2A Protocol v1.0 integration; it
// does not require a v1 module tag for trpc-agent-go. The trpc-a2a-go/v2 module
// version is independent of the A2A protocol version.
package a2aagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/trace"

	"trpc.group/trpc-go/trpc-a2a-go/v2/client"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	"trpc.group/trpc-go/trpc-a2a-go/v2/server"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	ia2a "trpc.group/trpc-go/trpc-agent-go/internal/a2a"
	itelemetry "trpc.group/trpc-go/trpc-agent-go/internal/telemetry"
	itrace "trpc.group/trpc-go/trpc-agent-go/internal/trace"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	defaultStreamingChannelSize    = 1024
	defaultNonStreamingChannelSize = 10
	defaultUserIDHeader            = "X-User-ID"
)

// A2AAgent is an agent that communicates with a remote A2A agent via A2A
// protocol. It adapts blocking and streaming message calls to agent Events; use
// trpc-a2a-go/v2/client directly for the task control plane (lookup,
// cancellation, resubscription, listing, or push configuration).
type A2AAgent struct {
	// options
	name                string
	description         string
	agentCard           *server.AgentCard      // Agent card and resolution state
	agentURL            string                 // Base URL used to discover the remote agent card
	eventConverter      A2AEventConverter      // Custom A2A event converters
	dataPartMappers     []A2ADataPartMapper    // Lightweight inbound DataPart mappers for default converter
	a2aMessageConverter InvocationA2AConverter // Custom A2A message converters for requests
	extraA2AOptions     []client.Option        // Additional A2A client options
	streamingBufSize    int                    // Buffer size for streaming responses
	transferStateKey    []string               // Keys in session state to transfer to the A2A agent message by metadata
	buildMessageHook    BuildMessageHook       // Hook called after A2A message is built but before it is sent
	userIDHeader        string                 // HTTP header name to send UserID to A2A server
	enableStreaming     *bool                  // Explicitly set streaming mode; nil means use agent card capability

	callCompletionCallback func(context.Context, CallCompletion)
	a2aClient              *client.A2AClient
}

// New creates a new A2AAgent.
func New(opts ...Option) (*A2AAgent, error) {
	agent := &A2AAgent{
		eventConverter:      &defaultA2AEventConverter{},
		a2aMessageConverter: &defaultEventA2AConverter{},
		streamingBufSize:    defaultStreamingChannelSize,
	}

	for _, opt := range opts {
		opt(agent)
	}

	if len(agent.dataPartMappers) > 0 {
		if converter, ok := agent.eventConverter.(*defaultA2AEventConverter); ok {
			for _, mapper := range agent.dataPartMappers {
				if mapper == nil {
					continue
				}
				converter.dataPartMappers = append(converter.dataPartMappers, mapper)
			}
		} else {
			log.Warn(
				"WithA2ADataPartMapper is ignored because WithCustomEventConverter provided a custom converter",
			)
		}
	}

	var agentURL string
	if agent.agentCard != nil {
		// v1.0 cards advertise endpoints via supportedInterfaces; the top-level
		// URL is deprecated. PrimaryURL prefers the former and falls back.
		agentURL = agent.agentCard.PrimaryURL()
	} else if agent.agentURL != "" {
		agentURL = agent.agentURL
	} else {
		log.Info("agent card or agent card url not set")
	}

	// Normalize the URL to ensure it has a proper scheme
	agentURL = ia2a.NormalizeURL(agentURL)

	// If agent card is not set, fetch it using A2A client's GetAgentCard method
	if agent.agentCard == nil {
		discoveryClient, err := client.NewA2AClient(agentURL, agent.extraA2AOptions...)
		if err != nil {
			return nil, fmt.Errorf("failed to create A2A client for %s: %w", agentURL, err)
		}
		agentCard, err := discoveryClient.GetAgentCard(context.Background(), "")
		if err != nil {
			return nil, fmt.Errorf("failed to fetch agent card from %s: %w", agentURL, err)
		}

		agent.agentCard = agentCard
	}
	card := *agent.agentCard
	card.SupportedInterfaces = slices.Clone(card.SupportedInterfaces)
	agent.agentCard = &card

	selectionCard := agent.agentCard
	if len(agent.agentCard.Signatures) > 0 {
		normalizedCard := *agent.agentCard
		normalizedCard.SupportedInterfaces = slices.Clone(normalizedCard.SupportedInterfaces)
		normalizedCard.AdditionalInterfaces = slices.Clone(normalizedCard.AdditionalInterfaces)
		normalizedCard.SecurityRequirements = slices.Clone(normalizedCard.SecurityRequirements)
		normalizedCard.Security = slices.Clone(normalizedCard.Security)
		selectionCard = &normalizedCard
	}
	selectionCard.NormalizeInterfaces()

	if agent.name == "" {
		agent.name = agent.agentCard.Name
	}
	if agent.description == "" {
		agent.description = agent.agentCard.Description
	}
	resolvedURL, clientOptions, err := resolveClientConfig(
		selectionCard,
		agentURL,
		agent.extraA2AOptions,
	)
	if err != nil {
		return nil, err
	}
	if len(agent.agentCard.Signatures) == 0 {
		agent.agentCard.URL = resolvedURL
	}
	if agent.callCompletionCallback != nil {
		// Install the observing default before explicit HTTP handler options.
		clientOptions = append([]client.Option{client.WithHTTPReqHandler(observingHTTPHandler{})}, clientOptions...)
	}
	a2aClient, err := client.NewA2AClient(resolvedURL, clientOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to create A2A client for %s: %w", resolvedURL, err)
	}
	agent.a2aClient = a2aClient

	return agent, nil
}

func resolveClientConfig(
	card *server.AgentCard,
	fallbackURL string,
	explicitOptions []client.Option,
) (string, []client.Option, error) {
	selectedInterface := firstSupportedInterface(card.SupportedInterfaces)
	resolvedURL := card.PrimaryURL()
	if selectedInterface != nil {
		resolvedURL = selectedInterface.URL
	} else if len(card.SupportedInterfaces) > 0 {
		selectedInterface = firstCompatibleVersionInterface(card.SupportedInterfaces)
		if selectedInterface == nil {
			return "", nil, fmt.Errorf(
				"agent card has no interface compatible with A2A protocol %s",
				protocol.ProtocolVersionV1,
			)
		}
		resolvedURL = selectedInterface.URL
	}
	if resolvedURL == "" {
		resolvedURL = fallbackURL
	}

	clientOptions := make([]client.Option, 0, len(explicitOptions)+2)
	if selectedInterface != nil {
		if selectedInterface.ProtocolBinding != "" {
			clientOptions = append(clientOptions, client.WithProtocolBinding(selectedInterface.ProtocolBinding))
		}
		if selectedInterface.Tenant != "" {
			clientOptions = append(clientOptions, client.WithTenant(selectedInterface.Tenant))
		}
	}
	// Explicit client options take precedence over values discovered from the
	// Agent Card.
	clientOptions = append(clientOptions, explicitOptions...)
	return ia2a.NormalizeURL(resolvedURL), clientOptions, nil
}

func firstSupportedInterface(interfaces []protocol.AgentInterface) *protocol.AgentInterface {
	var legacy *protocol.AgentInterface
	for i := range interfaces {
		binding := interfaces[i].ProtocolBinding
		if !strings.EqualFold(binding, protocol.ProtocolBindingJSONRPC) &&
			!strings.EqualFold(binding, protocol.ProtocolBindingHTTPJSON) {
			continue
		}
		if interfaces[i].ProtocolVersion == "" {
			if legacy == nil {
				legacy = &interfaces[i]
			}
			continue
		}
		if isCompatibleProtocolVersion(interfaces[i].ProtocolVersion) {
			return &interfaces[i]
		}
	}
	return legacy
}

func firstCompatibleVersionInterface(interfaces []protocol.AgentInterface) *protocol.AgentInterface {
	var legacy *protocol.AgentInterface
	for i := range interfaces {
		if interfaces[i].ProtocolVersion == "" {
			if legacy == nil {
				legacy = &interfaces[i]
			}
			continue
		}
		if isCompatibleProtocolVersion(interfaces[i].ProtocolVersion) {
			return &interfaces[i]
		}
	}
	return legacy
}

func isCompatibleProtocolVersion(version string) bool {
	if version == "" {
		return true
	}
	parts := strings.Split(version, ".")
	if len(parts) != 2 && len(parts) != 3 {
		return false
	}
	values := make([]uint64, len(parts))
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return false
		}
		values[i] = value
	}
	supported := strings.Split(protocol.ProtocolVersionV1, ".")
	return len(supported) == 2 &&
		strconv.FormatUint(values[0], 10) == supported[0] &&
		strconv.FormatUint(values[1], 10) == supported[1]
}

// sendErrorEvent sends an error event to the event channel.
func (r *A2AAgent) sendErrorEvent(
	ctx context.Context,
	eventChan chan<- *event.Event,
	invocation *agent.Invocation,
	err error,
) *model.ResponseError {
	respErr := model.ResponseErrorFromError(err, model.ErrorTypeRunError)
	agent.EmitEvent(ctx, invocation, eventChan, event.New(
		invocation.InvocationID,
		r.name,
		event.WithResponse(&model.Response{
			Object: model.ObjectTypeError,
			Error:  respErr,
		}),
	))
	return respErr
}

// validateA2ARequestOptions validates that all A2A request options are of the correct type
func (r *A2AAgent) validateA2ARequestOptions(invocation *agent.Invocation) error {
	if invocation.RunOptions.A2ARequestOptions == nil {
		return nil
	}

	for i, opt := range invocation.RunOptions.A2ARequestOptions {
		if _, ok := opt.(client.RequestOption); !ok {
			return fmt.Errorf("A2ARequestOptions[%d] is not a valid client.RequestOption, got type %T", i, opt)
		}
	}
	return nil
}

func (r *A2AAgent) setupInvocation(invocation *agent.Invocation) {
	invocation.Agent = r
	invocation.AgentName = r.name
}

// Run implements the Agent interface
func (r *A2AAgent) Run(ctx context.Context, invocation *agent.Invocation) (<-chan *event.Event, error) {
	if invocation == nil {
		return nil, errors.New("invocation is required")
	}

	var err error
	r.setupInvocation(invocation)
	useStreaming := r.shouldUseStreaming(invocation)
	ctx, span, startedSpan := itrace.StartSpan(
		ctx,
		invocation,
		fmt.Sprintf("%s %s", itelemetry.OperationInvokeAgent, r.name),
	)
	if startedSpan {
		itelemetry.TraceBeforeInvokeAgent(
			span,
			invocation,
			r.description,
			"",
			&model.GenerationConfig{Stream: useStreaming},
		)
	}
	tracker := itelemetry.NewInvokeAgentTracker(ctx, invocation, useStreaming, &err)
	if r.a2aClient == nil {
		if startedSpan {
			span.SetStatus(codes.Error, "A2A client is nil")
			span.SetAttributes(attribute.String(semconvtrace.KeyErrorType, itelemetry.ToErrorType(err, model.ErrorTypeRunError)))
			span.End()
		}
		return nil, fmt.Errorf("A2A client is nil")
	}
	// Validate A2A request options early
	if err := r.validateA2ARequestOptions(invocation); err != nil {
		if startedSpan {
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.String(semconvtrace.KeyErrorType, itelemetry.ToErrorType(err, model.ErrorTypeRunError)))
			span.End()
		}
		return nil, err
	}
	var (
		eventChan <-chan *event.Event
	)
	if useStreaming {
		eventChan, err = r.runStreaming(ctx, invocation)
	} else {
		eventChan, err = r.runNonStreaming(ctx, invocation)
	}
	if err != nil {
		if startedSpan {
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.String(semconvtrace.KeyErrorType, itelemetry.ToErrorType(err, model.ErrorTypeRunError)))
			span.End()
		}
		return nil, err
	}
	return r.wrapEventChannelWithTelemetry(ctx, invocation, eventChan, span, tracker, startedSpan), nil
}

// shouldUseStreaming determines whether to use streaming protocol.
//
// Priority:
//  1. Per-run override (agent.WithStream / invocation.RunOptions.Stream)
//  2. Agent option (WithEnableStreaming)
//  3. Agent card capability
//  4. Default false
func (r *A2AAgent) shouldUseStreaming(invocation *agent.Invocation) bool {
	// Per-run override.
	if invocation != nil && invocation.RunOptions.Stream != nil {
		return *invocation.RunOptions.Stream
	}

	// If explicitly set via option, use that value
	if r.enableStreaming != nil {
		return *r.enableStreaming
	}

	// Otherwise check if agent card supports streaming
	if r.agentCard != nil && r.agentCard.Capabilities.Streaming != nil {
		return *r.agentCard.Capabilities.Streaming
	}

	// Default to non-streaming if capabilities are not specified
	return false
}

// buildA2AMessage constructs A2A message from session events.
// It assembles a middleware chain around the base converter:
//
//	transferStateKey → user hook → base converter
//
// transferStateKey is the outermost layer so it always runs even if
// the user hook short-circuits (skips calling next).
func (r *A2AAgent) buildA2AMessage(invocation *agent.Invocation) (*protocol.Message, error) {
	if r.a2aMessageConverter == nil {
		return nil, fmt.Errorf("a2a message converter not set")
	}

	// Base converter function.
	convertFn := r.a2aMessageConverter.ConvertToA2AMessage

	// User hook layer wraps the base converter.
	if r.buildMessageHook != nil {
		convertFn = r.buildMessageHook(convertFn)
	}

	// Built-in layer (outermost): transfer state keys into message metadata.
	// Placed after hook so it always runs regardless of hook behavior.
	if len(r.transferStateKey) > 0 {
		convertFn = r.wrapWithTransferState(convertFn)
	}

	message, err := convertFn(r.name, invocation)
	if err != nil {
		return nil, fmt.Errorf("A2A message conversion failed: %w", err)
	}
	if message == nil {
		return nil, errors.New("A2A message conversion returned nil message")
	}
	return message, nil
}

// wrapWithTransferState returns a middleware that injects transferStateKey values
// from RuntimeState into the message metadata after calling next.
//
// Supported patterns:
//   - "*"        — transfer all keys
//   - "prefix*"  — transfer keys with the given prefix (e.g. "user.*" or "user*")
//   - "*suffix"  — transfer keys with the given suffix (e.g. "*.id" or "*id")
//   - "exact"    — transfer only the exact key
func (r *A2AAgent) wrapWithTransferState(next ConvertToA2AMessageFunc) ConvertToA2AMessageFunc {
	return func(agentName string, invocation *agent.Invocation) (*protocol.Message, error) {
		message, err := next(agentName, invocation)
		if err != nil {
			return nil, err
		}
		if message == nil {
			return nil, nil
		}
		if invocation.RunOptions.RuntimeState == nil {
			return message, nil
		}
		if message.Metadata == nil {
			message.Metadata = make(map[string]any)
		}
		for _, pattern := range r.transferStateKey {
			matchStateKeys(pattern, invocation.RunOptions.RuntimeState, message.Metadata)
		}
		return message, nil
	}
}

// matchStateKeys copies keys from src to dst that match the given pattern.
func matchStateKeys(pattern string, src map[string]any, dst map[string]any) {
	switch {
	case pattern == "*":
		for k, v := range src {
			dst[k] = v
		}
	case strings.HasPrefix(pattern, "*"):
		suffix := pattern[1:]
		for k, v := range src {
			if strings.HasSuffix(k, suffix) {
				dst[k] = v
			}
		}
	case strings.HasSuffix(pattern, "*"):
		prefix := pattern[:len(pattern)-1]
		for k, v := range src {
			if strings.HasPrefix(k, prefix) {
				dst[k] = v
			}
		}
	default:
		if v, ok := src[pattern]; ok {
			dst[pattern] = v
		}
	}
}

// runStreaming handles streaming A2A communication
func (r *A2AAgent) runStreaming(ctx context.Context, invocation *agent.Invocation) (<-chan *event.Event, error) {
	if r.eventConverter == nil {
		return nil, fmt.Errorf("event converter not set")
	}
	eventChan := make(chan *event.Event, r.streamingBufSize)
	runCtx := agent.CloneContext(ctx)
	go func(ctx context.Context) {
		defer close(eventChan)
		r.executeStreaming(ctx, invocation, eventChan)
	}(runCtx)
	return eventChan, nil
}

// executeStreaming executes the streaming A2A communication workflow.
func (r *A2AAgent) executeStreaming(ctx context.Context, invocation *agent.Invocation, eventChan chan<- *event.Event) {
	a2aMessage, err := r.buildA2AMessage(invocation)
	if err != nil {
		r.sendErrorEvent(
			ctx,
			eventChan,
			invocation,
			fmt.Errorf("failed to construct A2A message: %w", err),
		)
		return
	}

	requestOpts := r.buildRequestOptions(ctx, invocation)
	streamCtx, cancelStream := context.WithCancel(ctx)
	streamCtx, call := r.observeCall(streamCtx, protocol.MethodMessageStream)
	if call != nil {
		defer r.completeCall(ctx, call)
	}
	defer cancelStream()
	streamChan, err := r.a2aClient.StreamMessage(
		streamCtx,
		protocol.SendMessageParams{Message: *a2aMessage},
		requestOpts...,
	)
	if err != nil {
		err = fmt.Errorf("A2A streaming request failed to %s: %w", r.agentCard.URL, err)
		if call != nil {
			call.finishRequestError(err)
		}
		r.sendErrorEvent(ctx, eventChan, invocation, err)
		return
	}

	streamResult := r.processStreamingEvents(
		streamCtx,
		invocation,
		eventChan,
		streamChan,
	)
	if call != nil {
		call.TaskState = streamResult.taskState
		call.finish(streamResult.completionError(streamCtx, call.body))
	}
	if streamResult.terminalError != nil || streamResult.aborted {
		return
	}
	r.emitFinalEvent(
		ctx,
		invocation,
		eventChan,
		streamResult.responseID,
		streamResult.aggregatedContent,
		streamResult.aggregatedContentParts,
	)
}

// buildRequestOptions constructs A2A request options from invocation.
func (r *A2AAgent) buildRequestOptions(ctx context.Context, invocation *agent.Invocation) []client.RequestOption {
	var requestOpts []client.RequestOption
	if invocation.RunOptions.A2ARequestOptions != nil {
		for _, opt := range invocation.RunOptions.A2ARequestOptions {
			requestOpts = append(requestOpts, opt.(client.RequestOption))
		}
	}
	// Add UserID header if session has UserID
	if invocation.Session != nil && invocation.Session.UserID != "" {
		userIDHeader := r.userIDHeader
		if userIDHeader == "" {
			userIDHeader = defaultUserIDHeader
		}
		requestOpts = append(requestOpts, client.WithRequestHeader(userIDHeader, invocation.Session.UserID))
	}
	// Propagate trace context via HTTP headers (W3C Trace Context).
	traceHeaders := extractTraceHeaders(ctx)
	for k, v := range traceHeaders {
		requestOpts = append(requestOpts, client.WithRequestHeader(k, v))
	}
	return requestOpts
}

type streamingEventResult struct {
	responseID             string
	aggregatedContent      string
	aggregatedContentParts []model.ContentPart
	terminalError          *model.ResponseError
	callErr                error
	aborted                bool
	sawTask                bool
	sawTaskEnd             bool
	sawMessage             bool
	taskState              protocol.TaskState
}

// processStreamingEvents processes streaming events and aggregates content.
// Returns the response ID, aggregated content, and terminal error state.
func (r *A2AAgent) processStreamingEvents(
	ctx context.Context,
	invocation *agent.Invocation,
	eventChan chan<- *event.Event,
	streamChan <-chan protocol.StreamResponse,
) (result streamingEventResult) {
	var contentBuffer ia2a.StreamingTextBuffer
	var contentPartsBuffer ia2a.StreamingTextBuffer
	seenArtifactIDs := make(map[string]struct{})
	defer func() {
		result.aggregatedContent = contentBuffer.Content()
		result.aggregatedContentParts = contentPartsBuffer.ContentParts()
	}()

	for streamEvent := range streamChan {
		if err := agent.CheckContextCancelled(ctx); err != nil {
			result.aborted = true
			return result
		}
		result.observeTaskLifecycle(streamEvent.Result)

		artifactUpdate, _ := streamEvent.Result.(*protocol.TaskArtifactUpdateEvent)
		replacesArtifact := artifactUpdateReplacesSnapshot(
			artifactUpdate,
			seenArtifactIDs,
		)
		artifactContentRecorded := false

		events, err := r.eventConverter.ConvertStreamingToEvents(streamEvent, r.name, invocation)
		if err != nil {
			result.callErr = fmt.Errorf("custom event converter failed: %w", err)
			result.terminalError = r.sendErrorEvent(ctx, eventChan, invocation, result.callErr)
			return result
		}
		if r.callCompletionCallback != nil && result.callErr == nil {
			result.callErr = callResponseError(streamEvent.Result, events)
		}

		for _, evt := range events {
			if evt == nil {
				continue
			}
			r.flushPendingContentBeforeEvent(
				ctx,
				invocation,
				eventChan,
				evt,
				result.responseID,
				artifactUpdate,
				replacesArtifact,
				&contentBuffer,
			)
			var eventContent strings.Builder
			var eventContentParts []model.ContentPart
			result.responseID = r.aggregateEventContent(
				evt,
				result.responseID,
				&eventContent,
				&eventContentParts,
			)
			responseID := ""
			if evt.Response != nil {
				responseID = evt.Response.ID
			}
			if artifactUpdate == nil {
				contentBuffer.AppendContent(
					responseID,
					eventContent.String(),
					eventContentParts,
				)
				contentPartsBuffer.AppendContent(
					responseID,
					"",
					eventContentParts,
				)
			} else {
				r.aggregateArtifactMessageContent(
					evt,
					&eventContent,
					&eventContentParts,
				)
				content := eventContent.String()
				replace := replacesArtifact && !artifactContentRecorded
				if evt.Response == nil || evt.Response.IsPartial {
					contentBuffer.UpdateArtifactContent(
						responseID,
						artifactUpdate.Artifact.ArtifactID,
						content,
						eventContentParts,
						replace,
					)
				}
				contentPartsBuffer.UpdateArtifactContent(
					responseID,
					artifactUpdate.Artifact.ArtifactID,
					content,
					eventContentParts,
					replace,
				)
				artifactContentRecorded = true
			}
			// A repeated append=false update replaces the previous artifact
			// value. Expose it as a Message snapshot so consumers do not append
			// it to an earlier Delta.
			markArtifactReplacementSnapshot(evt, replacesArtifact)
			agent.EmitEvent(ctx, invocation, eventChan, evt)
			if evt.Response != nil &&
				evt.Response.Error != nil &&
				evt.Response.Done {
				result.terminalError = evt.Response.Error
				return result
			}
		}
		clearFilteredArtifactReplacement(
			&contentBuffer,
			&contentPartsBuffer,
			artifactUpdate,
			replacesArtifact,
			artifactContentRecorded,
		)
		if artifactUpdate != nil {
			seenArtifactIDs[artifactUpdate.Artifact.ArtifactID] = struct{}{}
		}
	}
	if result.sawTask && !result.sawTaskEnd {
		result.terminalError = r.sendErrorEvent(
			ctx,
			eventChan,
			invocation,
			errors.New("A2A stream closed before the task reached an end state"),
		)
	}
	return result
}

func (r *A2AAgent) flushPendingContentBeforeEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	eventChan chan<- *event.Event,
	evt *event.Event,
	fallbackResponseID string,
	artifactUpdate *protocol.TaskArtifactUpdateEvent,
	replacesArtifact bool,
	contentBuffer *ia2a.StreamingTextBuffer,
) {
	if evt.Response == nil || evt.Response.IsPartial {
		return
	}
	responseID := fallbackResponseID
	if evt.Response.ID != "" {
		responseID = evt.Response.ID
	}
	if artifactUpdate != nil && replacesArtifact {
		// The complete event owns this artifact snapshot. Remove its stale
		// partial text before flushing unrelated pending text.
		contentBuffer.UpdateArtifact(
			"",
			artifactUpdate.Artifact.ArtifactID,
			"",
			true,
		)
	}
	r.flushBufferedContent(
		ctx,
		invocation,
		eventChan,
		responseID,
		evt.Timestamp,
		contentBuffer,
	)
}

func clearFilteredArtifactReplacement(
	contentBuffer *ia2a.StreamingTextBuffer,
	contentPartsBuffer *ia2a.StreamingTextBuffer,
	update *protocol.TaskArtifactUpdateEvent,
	replacesArtifact bool,
	artifactContentRecorded bool,
) {
	if update == nil || !replacesArtifact || artifactContentRecorded {
		return
	}
	artifactID := update.Artifact.ArtifactID
	contentBuffer.UpdateArtifact("", artifactID, "", true)
	contentPartsBuffer.UpdateArtifact("", artifactID, "", true)
}

func artifactUpdateReplacesSnapshot(
	update *protocol.TaskArtifactUpdateEvent,
	seenArtifactIDs map[string]struct{},
) bool {
	if update == nil {
		return false
	}
	_, seen := seenArtifactIDs[update.Artifact.ArtifactID]
	appendChunk := update.Append != nil && *update.Append
	return seen && !appendChunk
}

func markArtifactReplacementSnapshot(evt *event.Event, replacement bool) {
	if !replacement || evt == nil || evt.Response == nil ||
		!evt.Response.IsPartial {
		return
	}
	for i := range evt.Response.Choices {
		choice := &evt.Response.Choices[i]
		delta := choice.Delta
		deltaHasPayload := model.HasPayload(delta) ||
			delta.ReasoningSignature != "" ||
			len(delta.ToolCalls) > 0 ||
			delta.ToolID != "" ||
			delta.ToolName != ""
		if !deltaHasPayload {
			continue
		}
		choice.Message = delta
		choice.Delta = model.Message{}
	}
}

func (r *A2AAgent) aggregateArtifactMessageContent(
	evt *event.Event,
	contentBuilder *strings.Builder,
	contentParts *[]model.ContentPart,
) {
	if evt == nil || contentBuilder.Len() > 0 ||
		contentParts != nil && len(*contentParts) > 0 {
		return
	}
	if evt.Response == nil || evt.Response.Error != nil ||
		!evt.Response.IsPartial || len(evt.Response.Choices) == 0 {
		return
	}
	choice := evt.Response.Choices[0]
	delta := choice.Delta
	deltaHasPayload := model.HasPayload(delta) ||
		delta.ReasoningSignature != "" ||
		len(delta.ToolCalls) > 0 ||
		delta.ToolID != "" ||
		delta.ToolName != ""
	if deltaHasPayload {
		return
	}
	if choice.Message.Content != "" {
		contentBuilder.WriteString(choice.Message.Content)
	}
	if contentParts != nil {
		*contentParts = append(*contentParts, choice.Message.ContentParts...)
	}
}

func (r *streamingEventResult) observeTaskLifecycle(streamEvent protocol.StreamEvent) {
	switch value := streamEvent.(type) {
	case *protocol.Message:
		r.sawMessage = r.sawMessage || value != nil
	case *protocol.Task:
		if value != nil {
			r.observeTaskState(value.Status.State)
		}
	case *protocol.TaskArtifactUpdateEvent:
		if value != nil {
			r.sawTask = true
		}
	case *protocol.TaskStatusUpdateEvent:
		if value != nil {
			r.observeTaskState(value.Status.State)
		}
	}
}

func (r *streamingEventResult) observeTaskState(state protocol.TaskState) {
	r.sawTask = true
	ended := taskRoundEnded(state)
	if ended || !r.sawTaskEnd {
		r.taskState = state
	}
	r.sawTaskEnd = r.sawTaskEnd || ended
}

func taskRoundEnded(state protocol.TaskState) bool {
	return state.Terminal() || state == protocol.TaskStateInputRequired ||
		state == protocol.TaskStateAuthRequired
}

// flushBufferedContent emits buffered streaming text as a complete assistant
// message before forwarding a non-partial event such as a tool call or tool
// response. This preserves the original turn order in session history.
func (r *A2AAgent) flushBufferedContent(
	ctx context.Context,
	invocation *agent.Invocation,
	eventChan chan<- *event.Event,
	fallbackResponseID string,
	anchorTimestamp time.Time,
	contentBuffer *ia2a.StreamingTextBuffer,
) {
	responseID, content, contentParts, ok := contentBuffer.TakeContent(
		fallbackResponseID,
	)
	if !ok {
		return
	}

	flushTime := time.Now()
	if !anchorTimestamp.IsZero() {
		flushTime = anchorTimestamp.Add(-1 * time.Nanosecond)
	}

	evt := event.New(
		invocation.InvocationID,
		r.name,
		event.WithResponse(&model.Response{
			ID:        responseID,
			Object:    model.ObjectTypeChatCompletion,
			Done:      false,
			IsPartial: false,
			Timestamp: flushTime,
			Created:   flushTime.Unix(),
			Choices: []model.Choice{{
				Message: model.Message{
					Role:         model.RoleAssistant,
					Content:      content,
					ContentParts: contentParts,
				},
			}},
		}),
	)
	evt.Timestamp = flushTime
	agent.EmitEvent(ctx, invocation, eventChan, evt)
}

// aggregateEventContent aggregates content from an event delta and returns the
// latest response ID.
func (r *A2AAgent) aggregateEventContent(
	evt *event.Event,
	responseID string,
	contentBuilder *strings.Builder,
	contentParts *[]model.ContentPart,
) string {
	if evt.Response == nil || evt.Response.Error != nil {
		return responseID
	}
	if len(evt.Response.Choices) == 0 {
		return responseID
	}

	if evt.Response.ID != "" {
		responseID = evt.Response.ID
	}

	if evt.Response.Choices[0].Delta.Content != "" {
		contentBuilder.WriteString(evt.Response.Choices[0].Delta.Content)
	}
	if contentParts != nil {
		*contentParts = append(
			*contentParts,
			evt.Response.Choices[0].Delta.ContentParts...,
		)
		if !evt.Response.IsPartial {
			*contentParts = append(
				*contentParts,
				evt.Response.Choices[0].Message.ContentParts...,
			)
		}
	}
	return responseID
}

// emitFinalEvent emits the final completion event.
func (r *A2AAgent) emitFinalEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	eventChan chan<- *event.Event,
	responseID string,
	aggregatedContent string,
	aggregatedContentParts []model.ContentPart,
) {
	agent.EmitEvent(ctx, invocation, eventChan, event.New(
		invocation.InvocationID,
		r.name,
		event.WithResponse(&model.Response{
			ID:        responseID,
			Object:    model.ObjectTypeChatCompletion,
			Done:      true,
			IsPartial: false,
			Timestamp: time.Now(),
			Created:   time.Now().Unix(),
			Choices: []model.Choice{{
				Message: model.Message{
					Role:         model.RoleAssistant,
					Content:      aggregatedContent,
					ContentParts: aggregatedContentParts,
				},
			}},
		}),
	))
}

// runNonStreaming handles non-streaming A2A communication
func (r *A2AAgent) runNonStreaming(ctx context.Context, invocation *agent.Invocation) (<-chan *event.Event, error) {
	eventChan := make(chan *event.Event, defaultNonStreamingChannelSize)
	runCtx := agent.CloneContext(ctx)
	go func(ctx context.Context) {
		defer close(eventChan)

		// Construct A2A message from session
		a2aMessage, err := r.buildA2AMessage(invocation)
		if err != nil {
			r.sendErrorEvent(
				ctx,
				eventChan,
				invocation,
				fmt.Errorf("failed to construct A2A message: %w", err),
			)
			return
		}

		historyLength := 0
		params := protocol.SendMessageParams{
			Message: *a2aMessage,
			Configuration: &protocol.SendMessageConfiguration{
				HistoryLength: &historyLength,
			},
		}
		requestOpts := r.buildRequestOptions(ctx, invocation)
		callCtx, call := r.observeCall(ctx, protocol.MethodMessageSend)
		if call != nil {
			defer r.completeCall(ctx, call)
		}
		result, err := r.a2aClient.SendMessage(callCtx, params, requestOpts...)
		if err != nil {
			err = fmt.Errorf("A2A request failed to %s: %w", r.agentCard.URL, err)
			if call != nil {
				call.finishRequestError(err)
			}
			r.sendErrorEvent(ctx, eventChan, invocation, err)
			return
		}

		// Convert A2A response to multiple events
		var msgResult protocol.SendMessageResponse
		var callErr error
		if result != nil {
			msgResult.Result = result.Result
		}
		if call != nil {
			if task := msgResult.GetTask(); task != nil {
				call.TaskState = task.Status.State
			} else if msgResult.GetMessage() == nil {
				callErr = errors.New("A2A response has no message or task")
			}
		}
		events, err := r.eventConverter.ConvertToEvents(msgResult, r.name, invocation)
		if err != nil {
			err = fmt.Errorf("custom event converter failed: %w", err)
			if call != nil {
				call.finish(err)
			}
			r.sendErrorEvent(ctx, eventChan, invocation, err)
			return
		}

		if call != nil {
			if callErr == nil {
				callErr = callResponseError(msgResult.Result, events)
			}
			call.finish(callErr)
		}
		// Emit all events
		for _, evt := range events {
			agent.EmitEvent(ctx, invocation, eventChan, evt)
		}
	}(runCtx)
	return eventChan, nil
}

func (r *A2AAgent) wrapEventChannelWithTelemetry(
	ctx context.Context,
	invocation *agent.Invocation,
	originalChan <-chan *event.Event,
	span sdktrace.Span,
	tracker *itelemetry.InvokeAgentTracker,
	startedSpan bool,
) <-chan *event.Event {
	wrappedChan := make(chan *event.Event, cap(originalChan))
	runCtx := agent.CloneContext(ctx)
	go func(ctx context.Context) {
		var fullRespEvent *event.Event
		var responseErrorType string
		tokenUsage := &itelemetry.TokenUsage{}
		defer func() {
			if fullRespEvent != nil && fullRespEvent.Response != nil {
				responseErrorType = ""
				if fullRespEvent.Response.Error != nil {
					responseErrorType = itelemetry.FormatResponseErrorLabel(
						fullRespEvent.Response.Error,
						model.ErrorTypeRunError,
					)
				}
			}
			if startedSpan && fullRespEvent != nil {
				log.DebugContext(ctx, "fullRespEvent is not ni")
				itelemetry.TraceAfterInvokeAgent(
					span,
					fullRespEvent,
					tokenUsage,
					tracker.FirstTokenTimeDuration(),
					model.ErrorTypeRunError,
				)
			}
			tracker.SetResponseErrorType(responseErrorType)
			tracker.RecordMetrics()()
			if startedSpan {
				span.End()
			}
			close(wrappedChan)
		}()
		for evt := range originalChan {
			if evt != nil && evt.Response != nil {
				tracker.TrackResponse(evt.Response)
				if !evt.Response.IsPartial {
					if evt.Response.Usage != nil {
						tokenUsage.PromptTokens += evt.Response.Usage.PromptTokens
						tokenUsage.CompletionTokens += evt.Response.Usage.CompletionTokens
						tokenUsage.TotalTokens += evt.Response.Usage.TotalTokens
					}
					fullRespEvent = evt
				}
			}
			if evt != nil && evt.Error != nil {
				responseErrorType = itelemetry.FormatResponseErrorLabel(
					evt.Error,
					model.ErrorTypeRunError,
				)
			}
			if err := event.EmitEvent(ctx, wrappedChan, evt); err != nil {
				return
			}
		}
	}(runCtx)

	return wrappedChan
}

// Tools implements the Agent interface
func (r *A2AAgent) Tools() []tool.Tool {
	// Remote A2A agents don't expose tools directly
	// Tools are handled by the remote agent
	return []tool.Tool{}
}

// Info implements the Agent interface
func (r *A2AAgent) Info() agent.Info {
	return agent.Info{
		Name:        r.name,
		Description: r.description,
	}
}

// SubAgents implements the Agent interface
func (r *A2AAgent) SubAgents() []agent.Agent {
	// Remote A2A agents don't have sub-agents in the local context
	return []agent.Agent{}
}

// FindSubAgent implements the Agent interface
func (r *A2AAgent) FindSubAgent(name string) agent.Agent {
	// Remote A2A agents don't have sub-agents in the local context
	return nil
}

// GetAgentCard returns the agent card.
func (r *A2AAgent) GetAgentCard() *server.AgentCard {
	return r.agentCard
}

// extractTraceHeaders extracts W3C Trace Context headers from ctx using the
// globally registered OpenTelemetry propagator. Returns a map of header
// key-value pairs (e.g. "traceparent" -> "00-..."). Returns nil when ctx
// carries no valid span context.
func extractTraceHeaders(ctx context.Context) map[string]string {
	propagator := otel.GetTextMapPropagator()
	carrier := propagation.MapCarrier{}
	propagator.Inject(ctx, carrier)
	if len(carrier) == 0 {
		return nil
	}
	return carrier
}
