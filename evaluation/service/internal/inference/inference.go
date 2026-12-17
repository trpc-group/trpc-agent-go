//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package inference runs agent sessions to generate invocations for evaluation.
package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalresult"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	itoolmock "trpc.group/trpc-go/trpc-agent-go/evaluation/internal/toolmock"
	tokenusage "trpc.group/trpc-go/trpc-agent-go/evaluation/internal/usage"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/toolmock"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/usersimulation"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

// Result contains all inference artifacts for one eval case.
type Result struct {
	Invocations     []*evalset.Invocation
	ExecutionTraces []*trace.Trace
	// InferenceStats contains resource measurements for the target agent.
	InferenceStats *evalresult.InferenceStats
}

// Inference executes the agent against the provided invocations.
func Inference(
	ctx context.Context,
	runner runner.Runner,
	invocations []*evalset.Invocation,
	initialSession *evalset.SessionInput,
	sessionID string,
	runOptions []agent.RunOption,
	opt ...Option,
) (*Result, error) {
	if len(invocations) == 0 {
		return nil, errors.New("invocations are empty")
	}
	if initialSession == nil {
		return nil, errors.New("session input is nil")
	}
	opts := newOptions(opt...)
	// Accumulate each invocation response.
	responseInvocations := make([]*evalset.Invocation, 0, len(invocations))
	executionTraces := make([]*trace.Trace, 0, len(invocations))
	inferenceStats := &evalresult.InferenceStats{}
	for _, invocation := range invocations {
		startTime := time.Now()
		responseInvocation, executionTrace, invocationTokenUsage, err := inferenceInvocationWithUsage(ctx, runner, sessionID, initialSession, invocation, runOptions, opts)
		inferenceStats.Duration += time.Since(startTime)
		inferenceStats.TokenUsage = tokenusage.Add(inferenceStats.TokenUsage, invocationTokenUsage)
		if err != nil && responseInvocation == nil && executionTrace == nil {
			return &Result{
				Invocations:     responseInvocations,
				ExecutionTraces: executionTraces,
				InferenceStats:  inferenceStats,
			}, err
		}
		responseInvocations = append(responseInvocations, responseInvocation)
		executionTraces = append(executionTraces, executionTrace)
		if err != nil {
			return &Result{
				Invocations:     responseInvocations,
				ExecutionTraces: executionTraces,
				InferenceStats:  inferenceStats,
			}, err
		}
	}
	return &Result{
		Invocations:     responseInvocations,
		ExecutionTraces: executionTraces,
		InferenceStats:  inferenceStats,
	}, nil
}

// InferenceWithConversationScenario executes the agent against a simulated multi-turn conversation.
func InferenceWithConversationScenario(
	ctx context.Context,
	r runner.Runner,
	simulator usersimulation.Simulator,
	evalCaseID string,
	scenario *evalset.ConversationScenario,
	initialSession *evalset.SessionInput,
	sessionID string,
	runOptions []agent.RunOption,
) (result *Result, err error) {
	if r == nil {
		return nil, errors.New("runner is nil")
	}
	if simulator == nil {
		return nil, errors.New("user simulator is nil")
	}
	if scenario == nil {
		return nil, errors.New("conversation scenario is nil")
	}
	if initialSession == nil {
		return nil, errors.New("session input is nil")
	}
	conversation, err := simulator.Start(ctx, &usersimulation.StartRequest{
		EvalCaseID:     evalCaseID,
		Scenario:       scenario,
		InitialSession: initialSession,
		SessionID:      sessionID,
	})
	if err != nil {
		return nil, fmt.Errorf("start user simulator: %w", err)
	}
	if conversation == nil {
		return nil, errors.New("user simulator conversation is nil")
	}
	inferenceStats := &evalresult.InferenceStats{}
	defer func() {
		if result != nil {
			result.InferenceStats = inferenceStats
		}
		closeErr := conversation.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close user simulator conversation: %w", closeErr))
		}
	}()
	result = &Result{
		Invocations:     make([]*evalset.Invocation, 0),
		ExecutionTraces: make([]*trace.Trace, 0),
		InferenceStats:  inferenceStats,
	}
	var lastTargetResponse *model.Message
	for {
		decision, nextErr := conversation.Next(ctx, &usersimulation.TurnRequest{LastTargetResponse: lastTargetResponse})
		if nextErr != nil {
			return result, fmt.Errorf("simulate next turn: %w", nextErr)
		}
		if decision == nil {
			return result, errors.New("simulate next turn: decision is nil")
		}
		if decision.Stop {
			return result, nil
		}
		if decision.Message == nil {
			return result, errors.New("simulate next turn: message is nil")
		}
		userMessage := *decision.Message
		if userMessage.Role == "" {
			userMessage.Role = model.RoleUser
		}
		if userMessage.Role != model.RoleUser {
			return result, fmt.Errorf("simulate next turn: invalid message role %q", userMessage.Role)
		}
		startTime := time.Now()
		responseInvocation, executionTrace, invocationTokenUsage, nextErr := inferenceInvocationWithUsage(ctx, r, sessionID, initialSession, &evalset.Invocation{
			UserContent: &userMessage,
		}, runOptions, nil)
		inferenceStats.Duration += time.Since(startTime)
		inferenceStats.TokenUsage = tokenusage.Add(inferenceStats.TokenUsage, invocationTokenUsage)
		if nextErr != nil {
			return result, nextErr
		}
		if responseInvocation.FinalResponse == nil {
			return result, errors.New("target final response is nil")
		}
		result.Invocations = append(result.Invocations, responseInvocation)
		result.ExecutionTraces = append(result.ExecutionTraces, executionTrace)
		lastTargetResponse = responseInvocation.FinalResponse
	}
}

// inferenceInvocation executes the agent for a single invocation.
func inferenceInvocation(
	ctx context.Context,
	r runner.Runner,
	sessionID string,
	initialSession *evalset.SessionInput,
	invocation *evalset.Invocation,
	runOptions []agent.RunOption,
	opts *options,
) (*evalset.Invocation, *trace.Trace, error) {
	responseInvocation, executionTrace, _, err := inferenceInvocationWithUsage(
		ctx, r, sessionID, initialSession, invocation, runOptions, opts,
	)
	return responseInvocation, executionTrace, err
}

func inferenceInvocationWithUsage(
	ctx context.Context,
	r runner.Runner,
	sessionID string,
	initialSession *evalset.SessionInput,
	invocation *evalset.Invocation,
	runOptions []agent.RunOption,
	opts *options,
) (*evalset.Invocation, *trace.Trace, *model.Usage, error) {
	if invocation.UserContent == nil {
		return nil, nil, nil, fmt.Errorf("invocation user content is nil for eval case invocation %q", invocation.InvocationID)
	}
	mergedOpts := make([]agent.RunOption, 0, 1+len(runOptions))
	mergedOpts = append(mergedOpts, runOptions...)
	toolMockEntries, err := selectToolMockEntries(invocation, opts)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(toolMockEntries) > 0 {
		toolMockPlugin, err := buildToolMockPlugin(toolMockEntries, opts.toolMockRunner)
		if err != nil {
			return nil, nil, nil, err
		}
		mergedOpts = append(mergedOpts, plugin.WithPlugins(toolMockPlugin))
	}
	if initialSession.State != nil {
		mergedOpts = append(mergedOpts, agent.WithRuntimeState(initialSession.State))
	}
	events, err := r.Run(
		ctx,
		initialSession.UserID,
		sessionID,
		*invocation.UserContent,
		mergedOpts...,
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("runner run: %w", err)
	}
	// Capture the invocation ID, final response, tool uses, and tool responses.
	var (
		invocationID        string
		finalResponse       *model.Message
		finalByInvID        = make(map[string]*model.Message)
		transfers           = make(map[string]string)
		fallbackFinal       *model.Message
		executionTrace      *trace.Trace
		inferenceTokenUsage *model.Usage
		eventErr            error
		tools               = make([]*evalset.Tool, 0)
		toolIDIdx           = make(map[string]int)
	)
	for event := range events {
		if event == nil {
			continue
		}
		// Intermediate handoffs may emit only tool or partial events.
		if event.ParentMetadata != nil && event.ParentMetadata.TriggerType == agent.TriggerTypeTransfer &&
			event.ParentInvocationID != "" && event.InvocationID != "" {
			transfers[event.ParentInvocationID] = event.InvocationID
		}
		if event.Response != nil && !event.Response.IsPartial {
			inferenceTokenUsage = tokenusage.Add(inferenceTokenUsage, event.Response.Usage)
		}
		if event.IsRunnerCompletion() {
			if event.InvocationID != "" {
				invocationID = event.InvocationID
			}
			if event.ExecutionTrace != nil {
				executionTrace = event.ExecutionTrace
			}
		} else if invocationID == "" && event.InvocationID != "" {
			invocationID = event.InvocationID
		}
		if message := eventFinalResponse(event); message != nil {
			if event.IsRunnerCompletion() {
				finalResponse = message
			} else if event.InvocationID != "" {
				finalByInvID[event.InvocationID] = message
			} else {
				fallbackFinal = message
			}
		}
		if event.Error != nil {
			eventErr = errors.Join(eventErr, fmt.Errorf("event: %w", event.Error))
			continue
		}
		if event.Response != nil && event.Response.IsPartial {
			continue
		}
		if event.IsFinalResponse() {
			continue
		}
		// Capture tool call uses.
		if event.IsToolCallResponse() {
			toolcalls, err := convertTools(event)
			if err != nil {
				eventErr = errors.Join(eventErr, fmt.Errorf("convert tool call response: %w", err))
				continue
			}
			for _, toolcall := range toolcalls {
				tools = append(tools, toolcall)
				toolIDIdx[toolcall.ID] = len(tools) - 1
			}
		}
		// Capture tool call responses.
		if event.IsToolResultResponse() {
			err := mergeToolResultResponse(event, toolIDIdx, tools)
			if err != nil {
				eventErr = errors.Join(eventErr, fmt.Errorf("convert tool result response: %w", err))
				continue
			}
		}
	}
	if finalResponse == nil && invocationID != "" {
		finalResponse = finalByInvID[invocationID]
		if finalResponse == nil {
			finalResponse = transferFinalResponse(invocationID, transfers, finalByInvID)
		}
	}
	if finalResponse == nil {
		finalResponse = fallbackFinal
	}
	if inferenceTokenUsage == nil && executionTrace != nil {
		inferenceTokenUsage = tokenusage.Add(nil, executionTrace.Usage)
	}
	result := &evalset.Invocation{
		InvocationID:  invocationID,
		MetricNames:   append([]string(nil), invocation.MetricNames...),
		UserContent:   invocation.UserContent,
		FinalResponse: finalResponse,
		Tools:         tools,
	}
	if eventErr != nil {
		return result, executionTrace, inferenceTokenUsage, eventErr
	}
	return result, executionTrace, inferenceTokenUsage, nil
}

func buildToolMockPlugin(entries []*toolmock.Tool, toolMockRunner runner.Runner) (plugin.Plugin, error) {
	p, err := itoolmock.NewPlugin(entries, toolMockRunner)
	if err != nil {
		return nil, fmt.Errorf("build tool mock plugin: %w", err)
	}
	return p, nil
}

func selectToolMockEntries(invocation *evalset.Invocation, opts *options) ([]*toolmock.Tool, error) {
	if opts == nil || opts.toolMockMode == "" {
		return nil, nil
	}
	if invocation == nil || invocation.ToolMock == nil {
		return nil, nil
	}
	switch opts.toolMockMode {
	case ToolMockModeActual:
		return invocation.ToolMock.Actual, nil
	case ToolMockModeExpected:
		return invocation.ToolMock.Expected, nil
	default:
		return nil, fmt.Errorf("invalid tool mock mode %q", opts.toolMockMode)
	}
}

// Follow only explicit handoffs rooted at the evaluated invocation. An
// AgentTool subtree can itself transfer without owning the user's answer.
func transferFinalResponse(root string, transfers map[string]string, finals map[string]*model.Message) *model.Message {
	id := root
	// Even malformed events with cyclic parent links must terminate.
	for hops := 0; hops <= len(transfers); hops++ {
		next, ok := transfers[id]
		if !ok {
			return finals[id]
		}
		id = next
	}
	return nil
}

func eventFinalResponse(evt *event.Event) *model.Message {
	if evt == nil || !evt.IsFinalResponse() || evt.Response == nil || len(evt.Response.Choices) == 0 {
		return nil
	}
	message := evt.Response.Choices[0].Message
	return &message
}

// convertTools converts the tool call to tools.
func convertTools(event *event.Event) ([]*evalset.Tool, error) {
	tools := []*evalset.Tool{}
	for _, choice := range event.Response.Choices {
		for _, toolCall := range choice.Message.ToolCalls {
			tool := &evalset.Tool{
				ID:        toolCall.ID,
				Name:      toolCall.Function.Name,
				Arguments: parseToolCallArguments(toolCall.Function.Arguments),
			}
			tools = append(tools, tool)
		}
	}
	return tools, nil
}

func parseToolCallArguments(arguments []byte) any {
	trimmed := strings.TrimSpace(string(arguments))
	if trimmed == "" {
		return map[string]any{}
	}
	var value any
	if err := json.Unmarshal([]byte(trimmed), &value); err == nil {
		return value
	}
	return string(arguments)
}

// mergeToolResultResponse merges the tool result response into the tools.
func mergeToolResultResponse(event *event.Event, toolIDIdx map[string]int, tools []*evalset.Tool) error {
	for _, choice := range event.Response.Choices {
		toolID := choice.Message.ToolID
		idx, ok := toolIDIdx[toolID]
		if !ok {
			return fmt.Errorf("tool ID %s not found in tool ID index for tool result response", toolID)
		}
		tools[idx].Result = parseToolResultContent(choice.Message.Content)
	}
	return nil
}

func parseToolResultContent(content string) any {
	var value any
	if err := json.Unmarshal([]byte(content), &value); err == nil {
		return value
	}
	return content
}
