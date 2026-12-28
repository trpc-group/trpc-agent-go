//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/calllimit"
	"trpc.group/trpc-go/trpc-agent-go/internal/jsonmap"
	"trpc.group/trpc-go/trpc-agent-go/internal/jsonrepair"
	"trpc.group/trpc-go/trpc-agent-go/internal/jsonutils"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata/responseshistory"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	itelemetry "trpc.group/trpc-go/trpc-agent-go/internal/telemetry"
	itool "trpc.group/trpc-go/trpc-agent-go/internal/tool"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolcall"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolretry"
	itrace "trpc.group/trpc-go/trpc-agent-go/internal/trace"
	"trpc.group/trpc-go/trpc-agent-go/internal/util"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
	"trpc.group/trpc-go/trpc-agent-go/tool/resultformat"
	"trpc.group/trpc-go/trpc-agent-go/tool/transfer"
)

const (
	// ErrorToolNotFound is the error message for tool not found.
	ErrorToolNotFound = "Error: tool not found"
	// ErrorCallableToolExecution is the error message for callable tool execution failed.
	ErrorCallableToolExecution = "Error: callable tool execution failed"
	// ErrorStreamableToolExecution is the error message for streamable tool execution failed.
	ErrorStreamableToolExecution = "Error: streamable tool execution failed"
	// ErrorMarshalResult is the error message for failed to marshal result.
	ErrorMarshalResult = "Error: failed to marshal result"
	// ErrorFormatResult is the error message for failed to format result.
	ErrorFormatResult = "Error: failed to format tool result"
	// ErrorToolCallNotExecuted is the error message prefix for tool calls
	// rejected before starting execution.
	ErrorToolCallNotExecuted = "Error: tool call not executed"
	// ErrorToolCallNotExecutedDeadlineExceeded is the synthesized tool error
	// message for sequential calls rejected before starting due to a batch deadline.
	ErrorToolCallNotExecutedDeadlineExceeded = ErrorToolCallNotExecuted + ": context deadline exceeded"
	// ErrorToolCallNotExecutedCanceled is the trace error message for calls
	// rejected before starting due to context cancellation.
	ErrorToolCallNotExecutedCanceled = ErrorToolCallNotExecuted + ": context canceled"
)

const (
	maxToolNameSuggestions    = 3
	maxToolNameDistance       = 3
	maxToolNameErrorNameRunes = 160
)

// funcRespCompletionTimeout is the default wait duration for ensuring a
// tool.response event has been processed by the session persistence layer.
const funcRespCompletionTimeout = 5 * time.Second

// funcRespDeadlinePersistenceTimeout bounds the fallback append used when a
// completed tool response cannot enter the runner event loop after deadline.
const funcRespDeadlinePersistenceTimeout = time.Second

const (
	knowledgeSearchToolName                    = "knowledge_search"
	knowledgeSearchWithAgenticFilterName       = "knowledge_search_with_agentic_filter"
	knowledgeSearchToolNameSuffix              = "_knowledge_search"
	knowledgeSearchWithAgenticFilterNameSuffix = "_knowledge_search_with_agentic_filter"
)

// summarizationSkipper is implemented by tools that can indicate whether
// the flow should skip a post-tool summarization step. This allows tools
// like AgentTool to mark their tool.response as final for the turn.
type summarizationSkipper interface {
	SkipSummarization() bool
}

// streamInnerPreference is implemented by tools that want to control whether
// the flow should treat them as streamable (forwarding inner deltas) or fall
// back to the callable path. When this returns false, the flow will not use
// the StreamableTool path even if the tool implements it.
type streamInnerPreference interface {
	StreamInner() bool
}

type innerTextModePreference interface {
	InnerTextMode() tool.InnerTextMode
}

type autoMemoryPollutionSource interface {
	PollutesAutoMemory() bool
}

type originalToolProvider interface {
	Original() tool.Tool
}

type toolEventStateDelta struct {
	tool            tool.Tool
	invocation      *agent.Invocation
	sessionBaseline session.StateMap
	args            []byte
	choice          model.Choice
	// stateDeltaInput is the tool result message content the framework would
	// send without a result formatter, so formatting never redefines the state
	// protocol. A ToolResultMessages rewrite still owns it.
	stateDeltaInput []byte
}

type resolvedToolContextKey struct{}
type stateDeltaSessionBaselineContextKey struct{}
type executingToolArgsContextKey struct{}
type skipToolStateDeltaContextKey struct{}
type skipToolSkipSummarizationContextKey struct{}

// toolResult holds the result of a single tool execution.
type toolResult struct {
	index      int
	event      *event.Event
	err        error
	stateDelta *toolEventStateDelta
	toolArgs   []byte
	toolName   string
	traceError string
	// unstarted marks calls rejected before execution started (including
	// synthesized deadline placeholders), so post-tool-result hooks skip them
	// and execution traces preserve their fixed not-executed marker without
	// copying arguments/output or rewriting them to a generic execution failure.
	unstarted bool
}

type toolRoundFinalization struct {
	stateDelta        map[string][]byte
	skipSummarization bool
	hasResults        bool
}

type toolResultRoundError struct {
	cause        error
	finalization toolRoundFinalization
}

func (e *toolResultRoundError) Error() string {
	return e.cause.Error()
}

func (e *toolResultRoundError) Unwrap() error {
	return e.cause
}

// toolAdmissionError records cancellation before the first execution attempt.
// A tool that started can return the same cause without being an admission failure.
type toolAdmissionError struct {
	cause error
}

func (e *toolAdmissionError) Error() string { return e.cause.Error() }
func (e *toolAdmissionError) Unwrap() error { return e.cause }

func admissionError(err error) error {
	if _, stop := agent.AsStopError(err); !stop && toolCallCanceledBeforeStart(false, err) {
		return &toolAdmissionError{cause: err}
	}
	return err
}

func admissionErrorForContext(ctx context.Context, err error) error {
	if err == nil || ctx == nil {
		return err
	}
	ctxErr := ctx.Err()
	if ctxErr == nil || !errors.Is(err, ctxErr) {
		return err
	}
	return admissionError(err)
}

func isToolAdmissionError(err error) bool {
	var rejected *toolAdmissionError
	return errors.As(err, &rejected)
}

func toolTraceError(err error) string {
	if err == nil {
		return ""
	}
	if !isToolAdmissionError(err) {
		return err.Error()
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ErrorToolCallNotExecutedDeadlineExceeded
	case errors.Is(err, context.Canceled):
		return ErrorToolCallNotExecutedCanceled
	default:
		return ErrorToolCallNotExecuted + ": " + err.Error()
	}
}

func isDeadlineAdmissionCancellation(ctx context.Context, err error) bool {
	return isToolAdmissionError(err) &&
		errors.Is(ctx.Err(), context.DeadlineExceeded) &&
		errors.Is(err, context.DeadlineExceeded)
}

func isParallelCancellationError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := agent.AsStopError(err); ok {
		return false
	}
	return isToolAdmissionError(err) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

type toolCallExecution struct {
	ctx          context.Context
	choices      []model.Choice
	modifiedArgs []byte
	// stateDeltaInput carries the content consumed by the tool state protocol,
	// as documented on toolEventStateDelta. It is populated even when rendering
	// the result later fails.
	stateDeltaInput []byte
	// resultProduced reports that execution reached a final result, whether it
	// came from the tool and its AfterTool callbacks or from a custom result
	// supplied by a BeforeTool callback or plugin. Everything that could commit
	// side effects has therefore already run, so a later failure while
	// rendering that result is a presentation failure and the session-state
	// effects behind it must still be recorded.
	resultProduced bool
	// A malformed call never started, but its siblings may still run.
	argumentsRejected bool
	shouldIgnoreError bool
	skipSummarization bool
}

// Default message used when transferring to a sub-agent without an explicit message.
// Users can override or disable it via SetDefaultTransferMessage.
var defaultTransferMessage = "Task delegated from coordinator"

// SetDefaultTransferMessage configures the message to inject when a sub-agent is
// called without an explicit message (model directly calls the sub-agent name).
func SetDefaultTransferMessage(message string) {
	defaultTransferMessage = message
}

// subAgentCall defines the input format for direct sub-agent tool calls.
// This handles cases where models call sub-agent names directly instead of using transfer_to_agent.
type subAgentCall struct {
	Message string `json:"message,omitempty"`
}

// FunctionCallResponseProcessor handles agent transfer operations after LLM responses.
type FunctionCallResponseProcessor struct {
	enableParallelTools       bool
	toolCallbacks             *tool.Callbacks
	toolRetryPolicy           *tool.RetryPolicy
	postToolResultHooks       []PostToolResultHook
	attachmentBudget          int
	toolNameSuggestionOptions toolNameSuggestionOptions
}

// FunctionCallResponseProcessorOption configures a function-call response processor.
type FunctionCallResponseProcessorOption func(*FunctionCallResponseProcessor)

type toolNameSuggestionOptions struct {
	maxSuggestions int
	maxDistance    int
}

// PostToolResultHook observes and may mutate a completed tool result event.
type PostToolResultHook func(
	ctx context.Context,
	invocation *agent.Invocation,
	ev *event.Event,
)

// WithToolCallRetryPolicy sets the retry policy used for single callable tool invocations.
func WithToolCallRetryPolicy(policy *tool.RetryPolicy) FunctionCallResponseProcessorOption {
	return func(p *FunctionCallResponseProcessor) {
		if policy == nil {
			p.toolRetryPolicy = nil
			return
		}
		p.toolRetryPolicy = policy
	}
}

// WithPostToolResultHook appends an internal hook after tool state delta is attached.
func WithPostToolResultHook(
	hook PostToolResultHook,
) FunctionCallResponseProcessorOption {
	return func(p *FunctionCallResponseProcessor) {
		if hook == nil {
			return
		}
		p.postToolResultHooks = append(p.postToolResultHooks, hook)
	}
}

// WithToolResultAttachmentBudget limits callback-managed attachments across
// one tool response processing pass. Non-positive values preserve the legacy
// unlimited behavior.
func WithToolResultAttachmentBudget(
	maxAttachments int,
) FunctionCallResponseProcessorOption {
	return func(p *FunctionCallResponseProcessor) {
		p.attachmentBudget = maxAttachments
	}
}

// WithToolNameSuggestions configures tool-not-found suggestion generation.
// Non-positive maxSuggestions or negative maxDistance disables suggestions.
func WithToolNameSuggestions(
	maxSuggestions int,
	maxDistance int,
) FunctionCallResponseProcessorOption {
	return func(p *FunctionCallResponseProcessor) {
		if maxSuggestions <= 0 || maxDistance < 0 {
			p.toolNameSuggestionOptions = toolNameSuggestionOptions{}
			return
		}
		p.toolNameSuggestionOptions = toolNameSuggestionOptions{
			maxSuggestions: maxSuggestions,
			maxDistance:    maxDistance,
		}
	}
}

// NewFunctionCallResponseProcessor creates a new transfer response processor.
func NewFunctionCallResponseProcessor(
	enableParallelTools bool,
	toolCallbacks *tool.Callbacks,
	opts ...FunctionCallResponseProcessorOption,
) *FunctionCallResponseProcessor {
	processor := &FunctionCallResponseProcessor{
		enableParallelTools:       enableParallelTools,
		toolCallbacks:             toolCallbacks,
		toolNameSuggestionOptions: defaultToolNameSuggestionOptions(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(processor)
		}
	}
	return processor
}

// ProcessResponse implements the flow.ResponseProcessor interface.
// It checks for transfer requests and handles agent handoffs by actually calling
// the target agent's Run method.
func (p *FunctionCallResponseProcessor) ProcessResponse(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	rsp *model.Response,
	ch chan<- *event.Event,
) {
	if invocation == nil || !rsp.IsToolCallResponse() || rsp.IsPartial {
		return
	}
	if invocation.EndInvocation && providerdata.ResponseRequestsActions(rsp) {
		// Leave these functions pending until resume completes the provider action.
		return
	}
	if toolIterationLimitExceeded(ctx, invocation, ch) {
		return
	}
	toolLimitReached := calllimit.RecordToolIteration(
		invocation,
		invocation.MaxToolIterations,
	)

	ctx, err := withActionExecutionBindings(ctx, invocation, req, rsp)
	if err != nil {
		invocation.EndInvocation = true
		_ = agent.EmitEvent(ctx, invocation, ch, event.NewErrorEvent(
			invocation.InvocationID, invocation.AgentName, model.ErrorTypeFlowError, err.Error(),
		))
		return
	}

	deferred, executable, unknown := p.toolExecutionDecision(
		ctx,
		invocation,
		req,
		rsp,
	)
	if deferred && !executable && !unknown {
		invocation.EndInvocation = true
		return
	}

	functioncallResponseEvent, err := p.handleFunctionCallsAndSendEventWithRequest(ctx, invocation, req, rsp, ch)
	// Tool-limit finalization needs this invocation to continue to another LLM
	// call. A deferred tool preserves the caller-executed lifecycle and ends the
	// current invocation, so do not leave unreachable finalization state behind.
	if toolLimitReached && !deferred {
		calllimit.ScheduleToolFinalization(invocation)
	}

	// Option one: set invocation.EndInvocation is true, and stop next step.
	// Option two: emit error event, maybe the LLM can correct this error and also need to wait for notice completion.
	// maybe the Option two is better.
	// Allow users to intervene in error handling through callbacks.
	finalizeInvocationAfterFunctionCalls(
		invocation,
		functioncallResponseEvent,
		deferred,
		err,
	)
}

func shouldEndInvocationOnToolError(err error) bool {
	if _, ok := agent.AsStopError(err); ok {
		return true
	}
	var rejected *toolAdmissionError
	return errors.As(err, &rejected)
}

func finalizeInvocationAfterFunctionCalls(
	invocation *agent.Invocation,
	ev *event.Event,
	deferred bool,
	err error,
) {
	if shouldEndInvocationOnToolError(err) || deferred {
		invocation.EndInvocation = true
		return
	}
	if err != nil || ev == nil || invocation.EndInvocation {
		return
	}
	// If the tool indicates skipping outer summarization, mark the invocation to end
	// after this tool response so the flow does not perform an extra LLM call.
	if ev.Actions != nil && ev.Actions.SkipSummarization {
		invocation.EndInvocation = true
	}
}

// toolIterationLimitExceeded ends the invocation and reports the limit before
// any tools execute. IncToolIteration also accounts for this tool-call round.
func toolIterationLimitExceeded(ctx context.Context, invocation *agent.Invocation, ch chan<- *event.Event) bool {
	var message string
	switch {
	case calllimit.Active(invocation):
		message = "tool calls are disabled during call limit finalization"
	case invocation.IncToolIteration():
		message = fmt.Sprintf("max tool iterations (%d) exceeded", invocation.MaxToolIterations)
	default:
		return false
	}
	invocation.EndInvocation = true
	emitToolIterationLimitError(ctx, invocation, ch, message)
	return true
}

func emitToolIterationLimitError(
	ctx context.Context,
	invocation *agent.Invocation,
	ch chan<- *event.Event,
	message string,
) {
	resp := &model.Response{
		Object: model.ObjectTypeError,
		Error: &model.ResponseError{
			Type:    model.ErrorTypeFlowError,
			Message: message,
		},
		Done: true,
	}
	agent.EmitEvent(ctx, invocation, ch, event.NewResponseEvent(
		invocation.InvocationID,
		invocation.AgentName,
		resp,
	))
}

func (p *FunctionCallResponseProcessor) toolExecutionDecision(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	rsp *model.Response,
) (deferred bool, executable bool, unknown bool) {
	if invocation == nil {
		return false, true, false
	}
	if req == nil || req.Tools == nil || rsp == nil {
		return false, true, false
	}
	if len(rsp.Choices) == 0 {
		return false, true, false
	}
	for _, tc := range rsp.Choices[0].Message.ToolCalls {
		tl, ok := executionToolForCall(ctx, tc, req.Tools)
		if !ok {
			unknown = true
			continue
		}
		if invocation.RunOptions.ShouldExecuteTool(ctx, tl) {
			executable = true
			continue
		}
		deferred = true
	}
	return deferred, executable, unknown
}

func (p *FunctionCallResponseProcessor) handleFunctionCallsAndSendEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
) (*event.Event, error) {
	return p.handleFunctionCallsAndSendEventWithRequest(
		ctx,
		invocation,
		&model.Request{Tools: tools},
		llmResponse,
		eventChan,
	)
}

func (p *FunctionCallResponseProcessor) handleFunctionCallsAndSendEventWithRequest(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	eventChan chan<- *event.Event,
) (*event.Event, error) {
	var tools map[string]tool.Tool
	if req != nil {
		tools = req.Tools
	}
	if p.shouldEmitToolResultEventPerToolCall(
		ctx,
		invocation,
		llmResponse,
		tools,
	) {
		return p.handleFunctionCallsAndSendPerCallResultEventsWithRequest(
			ctx,
			invocation,
			req,
			llmResponse,
			tools,
			eventChan,
		)
	}
	functionResponseEvent, err := p.handleFunctionCallsWithRequest(
		ctx,
		invocation,
		req,
		llmResponse,
		tools,
		eventChan,
	)
	if err != nil {
		// A later admission rejection must not discard results from tools
		// that already completed. Keep the existing deadline persistence path
		// while returning the original cancellation error to the caller.
		if !p.enableParallelTools && functionResponseEvent != nil &&
			errors.Is(err, context.DeadlineExceeded) &&
			errors.Is(ctx.Err(), context.DeadlineExceeded) {
			_, _ = emitFunctionResponseEventAndWait(
				ctx, invocation, eventChan, functionResponseEvent,
			)
		}
		log.ErrorfContext(
			ctx,
			"Function call handling failed for agent %s: %v",
			invocation.AgentName,
			err,
		)
		agent.EmitEvent(ctx, invocation, eventChan, event.NewErrorEvent(
			invocation.InvocationID,
			invocation.AgentName,
			model.ErrorTypeFlowError,
			err.Error(),
		))
		return nil, err
	}

	if functionResponseEvent == nil {
		return nil, nil
	}
	return emitFunctionResponseEventAndWait(
		ctx,
		invocation,
		eventChan,
		functionResponseEvent,
	)
}

// emitFunctionResponseEventAndWait publishes a tool-result or provider-action
// result event and waits for Runner processing. Active steering runs require an
// error-bearing persistence receipt and retain Runner's deduplicated appender
// before exposing the event to Runner so detached deadline fallbacks stay
// deduplicated even after invocation cleanup.
func emitFunctionResponseEventAndWait(
	ctx context.Context,
	invocation *agent.Invocation,
	eventChan chan<- *event.Event,
	functionResponseEvent *event.Event,
) (*event.Event, error) {
	if functionResponseEvent == nil {
		return nil, nil
	}
	functionResponseEvent.RequiresCompletion = true
	tracker := receipt.FromInvocation(invocation)
	if (steer.Enabled(invocation) && tracker != nil) || appender.IsActiveFallback(ctx, invocation) {
		// Freeze both the retained Runner appender and active-steering
		// fail-closed policy before handing the event to Runner so detached
		// deadline persistence retains them even after invocation cleanup.
		persistCtx := appender.WithActiveFallback(appender.Retain(ctx, invocation), invocation)
		deadlineEvent := functionResponseEvent.Clone()
		deadlineEvent.ID = functionResponseEvent.ID
		var err error
		if tracker != nil {
			err = tracker.EmitAndWait(
				ctx,
				invocation,
				eventChan,
				functionResponseEvent,
				funcRespWaitTimeout(ctx),
			)
		} else {
			err = receipt.ErrTrackerClosed
		}
		if err != nil {
			steer.Fail(invocation, err)
			// Only trigger Run-deadline fallback when the Run context itself
			// actually expired (not on plugin or storage-internal timeouts while
			// the Run context is still live). If Runner already closed the
			// tracker upon Run expiration before EmitAndWait ran, allow the
			// single active fail-closed fallback as well.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) &&
				(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, receipt.ErrTrackerClosed)) {
				if persistErr := persistFunctionResponseAfterDeadline(
					persistCtx,
					invocation,
					deadlineEvent,
				); persistErr != nil {
					log.WarnfContext(
						ctx,
						"Persist tool response after deadline failed: %v",
						persistErr,
					)
				}
			}
			return nil, err
		}
		return functionResponseEvent, nil
	}
	emitErr := agent.EmitEvent(
		ctx,
		invocation,
		eventChan,
		functionResponseEvent,
	)
	if errors.Is(emitErr, context.DeadlineExceeded) {
		if persistErr := persistFunctionResponseAfterDeadline(
			ctx,
			invocation,
			functionResponseEvent,
		); persistErr != nil {
			log.WarnfContext(
				ctx,
				"Persist tool response after deadline failed: %v",
				persistErr,
			)
		}
		return nil, emitErr
	}
	if emitErr != nil {
		return nil, emitErr
	}

	if !appender.IsAttached(invocation) {
		return functionResponseEvent, nil
	}

	completionID :=
		agent.GetAppendEventNoticeKey(functionResponseEvent.ID)
	timeout := funcRespWaitTimeout(ctx)
	err := invocation.AddNoticeChannelAndWait(ctx, completionID, timeout)
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if err != nil {
		log.WarnfContext(
			ctx,
			"Wait for tool response persistence failed: %v",
			err,
		)
	}
	return functionResponseEvent, nil
}

func (p *FunctionCallResponseProcessor) shouldEmitToolResultEventPerToolCall(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
) bool {
	if invocation == nil ||
		!invocation.RunOptions.ToolResultEventPerCallEnabled ||
		llmResponse == nil || len(llmResponse.Choices) == 0 {
		return false
	}
	toolCalls := llmResponse.Choices[0].Message.ToolCalls
	if len(toolCalls) <= 1 {
		return false
	}
	for _, toolCall := range toolCalls {
		tl, ok := executionToolForCall(ctx, toolCall, tools)
		if !ok {
			tl = findCompatibleTool(
				toolCall.Function.Name,
				tools,
				invocation,
			)
			if tl == nil {
				// Unknown tools produce an ordinary terminal error result.
				continue
			}
		}
		if !invocation.RunOptions.ShouldExecuteTool(ctx, tl) {
			// Deferred/external tools keep their existing lifecycle.
			return false
		}
		if runner, ok := itool.ResolveDeclaration(tl).(function.LongRunner); ok &&
			runner.LongRunning() {
			return false
		}
	}
	return true
}

func (p *FunctionCallResponseProcessor) handleFunctionCallsAndSendPerCallResultEventsWithRequest(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
) (*event.Event, error) {
	if p.attachmentBudget > 0 {
		ctx = tool.WithToolResultAttachmentBudget(
			ctx,
			p.attachmentBudget,
		)
	}
	toolCalls := providerdata.ToolCallsForExecution(llmResponse.Choices[0].Message)
	execute := p.executeToolCallsSequentiallyAndEmitPerCallResultEvents
	if p.enableParallelTools {
		execute = p.executeToolCallsInParallelAndEmitPerCallResultEvents
	}
	lastEvent, err := execute(
		ctx,
		invocation,
		req,
		llmResponse,
		toolCalls,
		tools,
		eventChan,
	)
	if err == nil {
		return lastEvent, nil
	}
	log.ErrorfContext(
		ctx,
		"Per-tool-call result event handling failed for agent %s: %v",
		invocation.AgentName,
		err,
	)
	errorEvent := event.NewErrorEvent(
		invocation.InvocationID,
		invocation.AgentName,
		model.ErrorTypeFlowError,
		err.Error(),
	)
	var roundErr *toolResultRoundError
	if errors.As(err, &roundErr) {
		errorEvent.StateDelta = cloneEventStateDelta(
			roundErr.finalization.stateDelta,
		)
		if roundErr.finalization.skipSummarization {
			markSkipSummarization(errorEvent)
		}
	}
	toolresultround.Mark(errorEvent, true)
	fallbackCtx := ctx
	if steer.Enabled(invocation) || appender.IsActiveFallback(ctx, invocation) {
		fallbackCtx = appender.WithActiveFallback(appender.Retain(ctx, invocation), invocation)
	}
	emitErr := agent.EmitEvent(ctx, invocation, eventChan, errorEvent)
	if emitErr != nil {
		if persistErr := persistFunctionResponseAfterDeadline(
			fallbackCtx,
			invocation,
			errorEvent,
		); persistErr != nil {
			log.WarnfContext(
				ctx,
				"Persist terminal tool-round event failed: %v",
				persistErr,
			)
		}
	}
	return nil, err
}

func persistFunctionResponseAfterDeadline(
	ctx context.Context,
	invocation *agent.Invocation,
	functionResponseEvent *event.Event,
) error {
	if functionResponseEvent == nil {
		return nil
	}
	persistCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		funcRespDeadlinePersistenceTimeout,
	)
	defer cancel()
	originalID := functionResponseEvent.ID
	routeEvent := sessionroute.SnapshotEventIdentity(functionResponseEvent)
	hasToolResultRoundMarker :=
		toolresultround.HasMarker(functionResponseEvent)
	toolResultRoundIncomplete :=
		toolresultround.IsIncomplete(functionResponseEvent)
	var parentMetadata *event.ParentInvocationMetadata
	if functionResponseEvent.ParentMetadata != nil {
		metadata := *functionResponseEvent.ParentMetadata
		parentMetadata = &metadata
	}
	// In active steering mode, Runner's retained appender coordinates single-
	// flight OnEvent plugin execution, snapshot reuse, and B1 first-write
	// dedup in one place. Hand it the pre-plugin event directly without
	// re-running plugins eagerly.
	if appender.IsActiveFallback(ctx, invocation) {
		activeCtx := appender.WithDedupeKey(persistCtx, originalID, originalID)
		attached, err := appender.Invoke(activeCtx, invocation, functionResponseEvent)
		if attached {
			return err
		}
		// Direct SessionService fallback without Runner appender still enforces
		// active fail-closed plugin semantics (never persisting raw original on
		// plugin error or panic).
		var pluginErr error
		functionResponseEvent, pluginErr = applyEventPluginsStrictAfterDeadline(
			persistCtx,
			invocation,
			functionResponseEvent,
		)
		if pluginErr != nil {
			return pluginErr
		}
		restoreEventRoutingFields(functionResponseEvent, routeEvent)
		functionResponseEvent.ParentMetadata = parentMetadata
		if hasToolResultRoundMarker {
			toolresultround.Mark(functionResponseEvent, toolResultRoundIncomplete)
		}
		return appendEventDirectlyAfterDeadline(persistCtx, invocation, routeEvent, functionResponseEvent)
	}
	functionResponseEvent = applyEventPluginsAfterDeadline(
		persistCtx,
		invocation,
		functionResponseEvent,
	)
	restoreEventRoutingFields(functionResponseEvent, routeEvent)
	functionResponseEvent.ParentMetadata = parentMetadata
	if hasToolResultRoundMarker {
		toolresultround.Mark(
			functionResponseEvent,
			toolResultRoundIncomplete,
		)
	}

	persistCtx = appender.WithDedupeKey(
		persistCtx,
		functionResponseEvent.ID,
		originalID,
	)
	attached, err := appender.Invoke(
		persistCtx,
		invocation,
		functionResponseEvent,
	)
	if err != nil {
		return err
	}
	if attached {
		return nil
	}
	return appendEventDirectlyAfterDeadline(persistCtx, invocation, routeEvent, functionResponseEvent)
}

func appendEventDirectlyAfterDeadline(
	ctx context.Context,
	invocation *agent.Invocation,
	routeEvent *event.Event,
	evt *event.Event,
) error {
	if invocation == nil || invocation.SessionService == nil {
		return errors.New("session service unavailable after deadline")
	}
	persistSession, routed := sessionroute.RouteEvent(
		invocation,
		routeEvent,
	)
	if !routed || persistSession == nil {
		persistSession = invocation.Session
	}
	if persistSession == nil {
		return errors.New("session unavailable after deadline")
	}
	return invocation.SessionService.AppendEvent(
		ctx,
		persistSession,
		evt,
	)
}

func applyEventPluginsStrictAfterDeadline(
	ctx context.Context,
	invocation *agent.Invocation,
	evt *event.Event,
) (result *event.Event, err error) {
	if evt == nil || invocation == nil || invocation.Plugins == nil {
		return evt, nil
	}
	defer func() {
		if v := recover(); v != nil {
			log.ErrorfContext(ctx, log.PanicPrefix+" panic in plugin OnEvent: %v\n%s", v, debug.Stack())
			result = nil
			err = fmt.Errorf("event plugin panicked: %v", v)
		}
	}()
	updated, pluginErr := invocation.Plugins.OnEvent(ctx, invocation, evt)
	if pluginErr != nil {
		log.ErrorfContext(ctx, "plugin OnEvent failed: %v", pluginErr)
		return nil, fmt.Errorf("event plugin: %w", pluginErr)
	}
	if updated == nil {
		return evt, nil
	}
	return updated, nil
}

func applyEventPluginsAfterDeadline(
	ctx context.Context,
	invocation *agent.Invocation,
	evt *event.Event,
) (result *event.Event) {
	if evt == nil || invocation == nil || invocation.Plugins == nil {
		return evt
	}
	defer func() {
		if v := recover(); v != nil {
			log.ErrorfContext(ctx, log.PanicPrefix+" panic in plugin OnEvent: %v\n%s", v, debug.Stack())
			result = evt
		}
	}()
	updated, err := invocation.Plugins.OnEvent(ctx, invocation, evt)
	if err != nil {
		log.ErrorfContext(ctx, "plugin OnEvent failed: %v", err)
		return evt
	}
	if updated == nil {
		return evt
	}
	return updated
}

func restoreEventRoutingFields(dst *event.Event, src *event.Event) {
	if dst == nil || src == nil {
		return
	}
	dst.RequestID = src.RequestID
	dst.InvocationID = src.InvocationID
	dst.ParentInvocationID = src.ParentInvocationID
	dst.Branch = src.Branch
	dst.FilterKey = src.FilterKey
}

func funcRespWaitTimeout(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return time.Until(deadline)
	}
	return funcRespCompletionTimeout
}

// handleFunctionCalls executes tool calls and returns a merged response event.
func (p *FunctionCallResponseProcessor) handleFunctionCalls(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
) (*event.Event, error) {
	return p.handleFunctionCallsWithRequest(
		ctx,
		invocation,
		&model.Request{Tools: tools},
		llmResponse,
		tools,
		eventChan,
	)
}

func (p *FunctionCallResponseProcessor) handleFunctionCallsWithRequest(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
) (*event.Event, error) {
	if p.attachmentBudget > 0 {
		ctx = tool.WithToolResultAttachmentBudget(
			ctx,
			p.attachmentBudget,
		)
	}
	toolCalls := providerdata.ToolCallsForExecution(llmResponse.Choices[0].Message)

	// If parallel tools are enabled AND multiple tool calls, execute concurrently
	if p.enableParallelTools && len(toolCalls) > 1 {
		return p.handleParallelFunctionCalls(
			ctx, invocation, req, llmResponse, toolCalls, tools, eventChan,
		)
	}

	toolResults := make([]toolResult, 0, len(toolCalls))
	var callErr error
	for i, tc := range toolCalls {
		result, err := p.executeSingleToolCallSequentialResult(
			ctx, invocation, llmResponse, tools, eventChan, i, tc,
		)
		if err != nil {
			if !isDeadlineAdmissionCancellation(ctx, err) || !hasCompletedToolEvent(toolResults) {
				// Explicit batch cancellation and callback child-context cancellation
				// do not enable deadline retention or batch state finalization.
				// Preserve prior execution metadata without unrewritten output.
				recordExecutionTraceToolResultsWithoutOutput(ctx, invocation, toolResults)
				recordExecutionTraceToolResult(ctx, invocation, result)
				return nil, err
			}
			callErr = err
			toolResults = p.appendUnstartedDeadlineToolResults(
				toolResults, invocation, llmResponse, toolCalls, i,
			)
			break
		}
		toolResults = append(toolResults, result)
	}
	toolCallResponsesEvents := p.attachStateDeltaToToolResults(
		ctx,
		invocation,
		toolResults,
	)

	if len(toolCallResponsesEvents) == 0 && invocation != nil {
		for _, tc := range toolCalls {
			tl, ok := executionToolForCall(ctx, tc, tools)
			if ok && !invocation.RunOptions.ShouldExecuteTool(ctx, tl) {
				return nil, nil
			}
		}
	}

	mergedEvent := p.buildMergedParallelEvent(
		ctx, invocation, llmResponse, tools, toolCalls, toolResults,
		toolCallResponsesEvents,
	)
	if err := p.applyAfterToolMessagesHooks(
		ctx,
		invocation,
		req,
		llmResponse,
		mergedEvent,
	); err != nil {
		if callErr != nil {
			// Neither history nor the trace may retain unapproved output.
			recordExecutionTraceToolResultsWithoutOutput(ctx, invocation, toolResults)
			return nil, callErr
		}
		return nil, err
	}
	recordExecutionTraceToolResults(ctx, invocation, toolResults, mergedEvent)
	return mergedEvent, callErr
}

func (p *FunctionCallResponseProcessor) handleParallelFunctionCalls(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	toolCalls []model.ToolCall,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
) (*event.Event, error) {
	mergedEvent, toolResults, err := p.executeToolCallsInParallel(
		ctx,
		invocation,
		llmResponse,
		toolCalls,
		tools,
		eventChan,
	)
	if err != nil {
		if isParallelCancellationError(err) {
			recordExecutionTraceToolResultsWithoutOutput(ctx, invocation, toolResults)
			return nil, err
		}
		recordExecutionTraceToolResults(ctx, invocation, toolResults, mergedEvent)
		return mergedEvent, err
	}
	if err := p.applyAfterToolMessagesHooks(
		ctx,
		invocation,
		req,
		llmResponse,
		mergedEvent,
	); err != nil {
		return nil, err
	}
	recordExecutionTraceToolResults(ctx, invocation, toolResults, mergedEvent)
	return mergedEvent, nil
}

func hasCompletedToolEvent(results []toolResult) bool {
	for _, result := range results {
		if result.event != nil {
			return true
		}
	}
	return false
}

// appendUnstartedDeadlineToolResults synthesizes ordinary error tool results
// for calls rejected before starting due to a batch deadline, without invoking
// tools, callbacks, state-delta providers, or post-tool-result hooks, so the
// batch can flow through the normal merge, AfterToolMessages, and
// deadline-persistence path. Synthesized entries are marked unstarted so
// execution traces record them with ErrorToolCallNotExecutedDeadlineExceeded
// and no arguments/output, matching all other admission-rejected calls.
func (p *FunctionCallResponseProcessor) appendUnstartedDeadlineToolResults(
	toolResults []toolResult,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	toolCalls []model.ToolCall,
	firstUnstarted int,
) []toolResult {
	for i := firstUnstarted; i < len(toolCalls); i++ {
		tc := toolCalls[i]
		choice := p.createErrorChoice(i, tc.ID, ErrorToolCallNotExecutedDeadlineExceeded)
		choice.Message.ToolName = tc.Function.Name
		toolEvent := newToolCallResponseEvent(
			invocation,
			llmResponse,
			[]model.Choice{*choice},
		)
		annotateToolCallArgs(toolEvent, tc, tc.Function.Arguments)
		toolResults = append(toolResults, toolResult{
			index:      i,
			event:      toolEvent,
			toolArgs:   tc.Function.Arguments,
			toolName:   tc.Function.Name,
			traceError: ErrorToolCallNotExecutedDeadlineExceeded,
			unstarted:  true,
		})
	}
	return toolResults
}

func (p *FunctionCallResponseProcessor) executeToolCallsSequentiallyAndEmitPerCallResultEvents(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	toolCalls []model.ToolCall,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
) (*event.Event, error) {
	stateResults := make([]toolResult, len(toolCalls))
	var (
		lastEvent    *event.Event
		finalization toolRoundFinalization
	)
	for i, toolCall := range toolCalls {
		result, err := p.executeSingleToolCallSequentialResult(
			ctx,
			invocation,
			llmResponse,
			tools,
			eventChan,
			i,
			toolCall,
		)
		if err != nil {
			recordExecutionTraceToolResult(ctx, invocation, result)
			return lastEvent, p.finalizeToolRoundError(
				ctx,
				invocation,
				stateResults,
				finalization,
				err,
			)
		}
		if result.event == nil {
			err = fmt.Errorf(
				"per-tool-call result missing terminal event for tool %q",
				toolCall.Function.Name,
			)
			return lastEvent, p.finalizeToolRoundError(
				ctx,
				invocation,
				stateResults,
				finalization,
				err,
			)
		}
		stateResults[i] = cloneToolResultForStateFinalization(result)
		result.event.StateDelta = nil
		clearSkipSummarization(result.event)
		if i == len(toolCalls)-1 {
			finalization = p.applyToolRoundStateToFinalResult(
				ctx,
				invocation,
				stateResults,
				result.event,
			)
		}
		lastEvent, err = p.applyAfterToolMessagesAndEmit(
			ctx,
			invocation,
			req,
			llmResponse,
			eventChan,
			result,
			i < len(toolCalls)-1,
		)
		if err != nil {
			return lastEvent, p.finalizeToolRoundError(
				ctx,
				invocation,
				stateResults,
				finalization,
				err,
			)
		}
		recordExecutionTraceToolResults(ctx, invocation, []toolResult{result}, result.event)
	}
	return lastEvent, nil
}

func (p *FunctionCallResponseProcessor) executeToolCallsInParallelAndEmitPerCallResultEvents(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	toolCalls []model.ToolCall,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
) (*event.Event, error) {
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	resultChan, wait := p.startParallelToolCalls(
		batchCtx,
		invocation,
		llmResponse,
		toolCalls,
		tools,
		eventChan,
		true,
	)

	stateResults := make([]toolResult, len(toolCalls))
	traceResults := make([]toolResult, len(toolCalls))
	received := 0
	var (
		lastEvent     *event.Event
		processingErr error
		toolErr       error
		finalization  toolRoundFinalization
	)
	for result := range resultChan {
		received++
		if result.err != nil {
			if result.event != nil {
				traceResults[result.index] = result
			}
			if _, isStop := agent.AsStopError(result.err); isStop {
				if _, alreadyStop := agent.AsStopError(toolErr); !alreadyStop {
					toolErr = result.err
				}
				cancel()
			} else if toolErr == nil && processingErr == nil {
				toolErr = result.err
				cancel()
			}
			continue
		}
		if processingErr != nil {
			if result.event != nil {
				stateResults[result.index] =
					cloneToolResultForStateFinalization(result)
				if shouldPersistParallelPerCallResultAfterDeadline(
					ctx,
					invocation,
					processingErr,
					result,
				) {
					p.persistParallelPerCallResultAfterDeadline(
						ctx,
						invocation,
						req,
						llmResponse,
						result,
					)
				}
			}
			continue
		}
		if result.event == nil {
			processingErr = fmt.Errorf(
				"per-tool-call result missing terminal event at index %d",
				result.index,
			)
			cancel()
			continue
		}
		stateResults[result.index] = cloneToolResultForStateFinalization(result)
		result.event.StateDelta = nil
		clearSkipSummarization(result.event)
		if received == len(toolCalls) && toolErr == nil {
			finalization = p.applyToolRoundStateToFinalResult(
				ctx,
				invocation,
				stateResults,
				result.event,
			)
		}
		var err error
		lastEvent, err = p.applyAfterToolMessagesAndEmit(
			ctx,
			invocation,
			req,
			llmResponse,
			eventChan,
			result,
			received < len(toolCalls) || toolErr != nil,
		)
		if err != nil {
			processingErr = err
			cancel()
			continue
		}
		traceResults[result.index] = result
	}
	if err := firstNonNilErr(toolErr, processingErr, wait()); err != nil {
		recordExecutionTraceToolResults(
			ctx,
			invocation,
			p.compactToolResults(traceResults),
			nil,
		)
		return lastEvent, p.finalizeToolRoundError(
			ctx,
			invocation,
			stateResults,
			finalization,
			err,
		)
	}
	if received != len(toolCalls) {
		err := fmt.Errorf(
			"per-tool-call result count %d does not match tool call count %d",
			received,
			len(toolCalls),
		)
		return lastEvent, p.finalizeToolRoundError(
			ctx,
			invocation,
			stateResults,
			finalization,
			err,
		)
	}
	recordExecutionTraceToolResults(
		ctx,
		invocation,
		p.compactToolResults(traceResults),
		nil,
	)
	return lastEvent, nil
}

func shouldPersistParallelPerCallResultAfterDeadline(
	ctx context.Context,
	invocation *agent.Invocation,
	processingErr error,
	result toolResult,
) bool {
	if result.unstarted || result.event == nil {
		return false
	}
	if !steer.Enabled(invocation) && !appender.IsActiveFallback(ctx, invocation) {
		return false
	}
	return errors.Is(ctx.Err(), context.DeadlineExceeded) &&
		(errors.Is(processingErr, context.DeadlineExceeded) ||
			errors.Is(processingErr, receipt.ErrTrackerClosed))
}

func (p *FunctionCallResponseProcessor) persistParallelPerCallResultAfterDeadline(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	result toolResult,
) {
	toolEvent := result.event
	toolEvent.StateDelta = nil
	clearSkipSummarization(toolEvent)
	hookCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		funcRespDeadlinePersistenceTimeout,
	)
	defer cancel()
	if err := p.applyAfterToolMessagesHooks(
		hookCtx,
		invocation,
		req,
		llmResponse,
		toolEvent,
	); err != nil {
		log.WarnfContext(
			ctx,
			"AfterToolMessages failed during parallel deadline fallback: %v",
			err,
		)
		return
	}
	toolresultround.Mark(toolEvent, true)
	toolEvent.RequiresCompletion = true
	persistCtx := appender.WithActiveFallback(appender.Retain(ctx, invocation), invocation)
	if err := persistFunctionResponseAfterDeadline(
		persistCtx,
		invocation,
		toolEvent,
	); err != nil {
		log.WarnfContext(
			ctx,
			"Persist parallel tool response after deadline failed: %v",
			err,
		)
	}
}

func cloneToolResultForStateFinalization(result toolResult) toolResult {
	cloned := result
	cloned.event = result.event.Clone()
	if result.event != nil && cloned.event != nil {
		cloned.event.ID = result.event.ID
		cloned.event.Version = result.event.Version
		cloned.event.FilterKey = result.event.FilterKey
		if result.event.ParentMetadata != nil {
			parentMetadata := *result.event.ParentMetadata
			cloned.event.ParentMetadata = &parentMetadata
		}
		deepCloneToolResultResponseMessages(cloned.event.Response)
	}
	return cloned
}

func deepCloneToolResultResponseMessages(response *model.Response) {
	if response == nil {
		return
	}
	for i := range response.Choices {
		choice := &response.Choices[i]
		choice.Message = cloneToolResultMessage(choice.Message)
		choice.Delta = cloneToolResultMessage(choice.Delta)
		if choice.FinishReason != nil {
			finishReason := *choice.FinishReason
			choice.FinishReason = &finishReason
		}
	}
}

func cloneToolResultMessage(message model.Message) model.Message {
	cloned := message
	cloned.ContentParts = cloneToolResultContentParts(message.ContentParts)
	cloned.ToolCalls = cloneToolResultToolCalls(message.ToolCalls)
	return cloned
}

func cloneToolResultContentParts(
	parts []model.ContentPart,
) []model.ContentPart {
	if parts == nil {
		return nil
	}
	cloned := make([]model.ContentPart, len(parts))
	for i, part := range parts {
		cloned[i] = part
		if part.Text != nil {
			text := *part.Text
			cloned[i].Text = &text
		}
		if part.Image != nil {
			image := *part.Image
			image.Data = append([]byte(nil), part.Image.Data...)
			cloned[i].Image = &image
		}
		if part.Audio != nil {
			audio := *part.Audio
			audio.Data = append([]byte(nil), part.Audio.Data...)
			cloned[i].Audio = &audio
		}
		if part.Video != nil {
			video := *part.Video
			video.Data = append([]byte(nil), part.Video.Data...)
			cloned[i].Video = &video
		}
		if part.File != nil {
			file := *part.File
			file.Data = append([]byte(nil), part.File.Data...)
			cloned[i].File = &file
		}
		if part.ContentRef != nil {
			contentRef := *part.ContentRef
			cloned[i].ContentRef = &contentRef
		}
	}
	return cloned
}

func cloneToolResultToolCalls(toolCalls []model.ToolCall) []model.ToolCall {
	if toolCalls == nil {
		return nil
	}
	cloned := make([]model.ToolCall, len(toolCalls))
	for i, toolCall := range toolCalls {
		cloned[i] = toolCall
		cloned[i].Function.Arguments = append(
			[]byte(nil),
			toolCall.Function.Arguments...,
		)
		if toolCall.Index != nil {
			index := *toolCall.Index
			cloned[i].Index = &index
		}
		cloned[i].ExtraFields = jsonmap.Clone(toolCall.ExtraFields)
	}
	return cloned
}

func (p *FunctionCallResponseProcessor) applyToolRoundStateToFinalResult(
	ctx context.Context,
	invocation *agent.Invocation,
	stateResults []toolResult,
	lastEvent *event.Event,
) toolRoundFinalization {
	if lastEvent == nil {
		return toolRoundFinalization{}
	}
	finalization := p.finalizeToolRoundState(
		ctx,
		invocation,
		stateResults,
	)
	if len(finalization.stateDelta) > 0 {
		lastEvent.StateDelta = cloneEventStateDelta(
			finalization.stateDelta,
		)
	}
	clearSkipSummarization(lastEvent)
	if finalization.skipSummarization {
		markSkipSummarization(lastEvent)
	}
	return finalization
}

func (p *FunctionCallResponseProcessor) finalizeToolRoundState(
	ctx context.Context,
	invocation *agent.Invocation,
	stateResults []toolResult,
) toolRoundFinalization {
	stateEvents := p.attachStateDeltaToToolResults(
		ctx,
		invocation,
		stateResults,
	)
	return toolRoundFinalization{
		stateDelta: cloneEventStateDelta(
			collectStateDelta(stateEvents),
		),
		skipSummarization: shouldSkipSummarization(stateEvents),
		hasResults:        len(stateEvents) > 0,
	}
}

func (p *FunctionCallResponseProcessor) finalizeToolRoundError(
	ctx context.Context,
	invocation *agent.Invocation,
	stateResults []toolResult,
	finalization toolRoundFinalization,
	cause error,
) error {
	if cause == nil {
		return nil
	}
	if !finalization.hasResults {
		finalization = p.finalizeToolRoundState(
			ctx,
			invocation,
			stateResults,
		)
	}
	if !finalization.hasResults {
		return cause
	}
	return &toolResultRoundError{
		cause:        cause,
		finalization: finalization,
	}
}

func (p *FunctionCallResponseProcessor) applyAfterToolMessagesAndEmit(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	eventChan chan<- *event.Event,
	result toolResult,
	toolResultRoundIncomplete bool,
) (*event.Event, error) {
	toolResultEvent := result.event
	if err := p.applyAfterToolMessagesHooks(
		ctx,
		invocation,
		req,
		llmResponse,
		toolResultEvent,
	); err != nil {
		return nil, err
	}
	toolresultround.Mark(
		toolResultEvent,
		toolResultRoundIncomplete,
	)
	return emitFunctionResponseEventAndWait(
		ctx,
		invocation,
		eventChan,
		toolResultEvent,
	)
}

type afterToolMessagesManager interface {
	AfterToolMessages(
		context.Context,
		*plugin.AfterToolMessagesArgs,
	) (*plugin.AfterToolMessagesResult, error)
}

func (p *FunctionCallResponseProcessor) applyAfterToolMessagesHooks(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	llmResponse *model.Response,
	toolResultEvent *event.Event,
) error {
	if invocation == nil || invocation.Plugins == nil ||
		toolResultEvent == nil || toolResultEvent.Response == nil {
		return nil
	}
	hooks, ok := invocation.Plugins.(afterToolMessagesManager)
	if !ok {
		return nil
	}
	toolResultMessages := toolResultMessagesFromEvent(toolResultEvent)
	if len(toolResultMessages) == 0 {
		return nil
	}
	args := &plugin.AfterToolMessagesArgs{
		Invocation:         invocation,
		Request:            req,
		ToolCallResponse:   llmResponse,
		ToolResultEvent:    toolResultEvent,
		Messages:           afterToolMessagesView(req, llmResponse, toolResultMessages),
		ToolCalls:          toolCallsFromResponse(llmResponse),
		ToolResultMessages: cloneModelMessages(toolResultMessages),
	}
	result, err := hooks.AfterToolMessages(ctx, args)
	if err != nil {
		return err
	}
	if result == nil || len(result.ToolResultMessages) == 0 {
		return nil
	}
	choices, err := replacementToolChoices(
		toolResultEvent.Response.Choices,
		result.ToolResultMessages,
	)
	if err != nil {
		return err
	}
	toolResultEvent.Response.Choices = choices
	return nil
}

func toolResultMessagesFromEvent(ev *event.Event) []model.Message {
	if ev == nil || ev.Response == nil {
		return nil
	}
	messages := make([]model.Message, 0, len(ev.Response.Choices))
	for _, choice := range ev.Response.Choices {
		msg := choice.Message
		if msg.ToolID == "" && choice.Delta.ToolID != "" {
			msg = choice.Delta
		}
		if msg.ToolID == "" || !model.HasPayload(msg) {
			continue
		}
		messages = append(messages, msg)
	}
	return messages
}

func afterToolMessagesView(
	req *model.Request,
	llmResponse *model.Response,
	toolResultMessages []model.Message,
) []model.Message {
	var messages []model.Message
	if req != nil && len(req.Messages) > 0 {
		messages = append(messages, req.Messages...)
	}
	if msg, ok := assistantMessageFromToolCallResponse(llmResponse); ok {
		messages = append(messages, msg)
	}
	messages = append(messages, toolResultMessages...)
	return cloneModelMessages(messages)
}

func assistantMessageFromToolCallResponse(
	rsp *model.Response,
) (model.Message, bool) {
	if rsp == nil || len(rsp.Choices) == 0 {
		return model.Message{}, false
	}
	msg := rsp.Choices[0].Message
	if len(msg.ToolCalls) > 0 || model.HasPayload(msg) {
		return msg, true
	}
	delta := rsp.Choices[0].Delta
	if len(delta.ToolCalls) > 0 || model.HasPayload(delta) {
		return delta, true
	}
	return model.Message{}, false
}

func toolCallsFromResponse(rsp *model.Response) []model.ToolCall {
	if rsp == nil || len(rsp.Choices) == 0 {
		return nil
	}
	calls := rsp.Choices[0].Message.ToolCalls
	if len(calls) == 0 {
		calls = rsp.Choices[0].Delta.ToolCalls
	}
	if len(calls) == 0 {
		return nil
	}
	out := make([]model.ToolCall, len(calls))
	copy(out, calls)
	return out
}

func replacementToolChoices(
	originalChoices []model.Choice,
	replacements []model.Message,
) ([]model.Choice, error) {
	original := toolChoiceIndexByID(originalChoices)
	if len(original) == 0 {
		return nil, errors.New("after tool messages: original tool result messages are empty")
	}
	if len(replacements) != len(original) {
		return nil, fmt.Errorf(
			"after tool messages: replacement count %d does not match original tool result count %d",
			len(replacements),
			len(original),
		)
	}
	byID := make(map[string]model.Message, len(replacements))
	for _, msg := range replacements {
		if msg.ToolID == "" {
			return nil, errors.New("after tool messages: replacement tool message missing tool id")
		}
		if msg.Role != model.RoleTool {
			return nil, fmt.Errorf(
				"after tool messages: replacement for tool id %q must use role %q",
				msg.ToolID,
				model.RoleTool,
			)
		}
		if _, ok := byID[msg.ToolID]; ok {
			return nil, fmt.Errorf(
				"after tool messages: replacement contains duplicate tool id %q",
				msg.ToolID,
			)
		}
		byID[msg.ToolID] = msg
	}
	choices := make([]model.Choice, 0, len(original))
	for _, choice := range originalChoices {
		msg := choice.Message
		if msg.ToolID == "" && choice.Delta.ToolID != "" {
			msg = choice.Delta
		}
		if msg.ToolID == "" {
			continue
		}
		replacement, ok := byID[msg.ToolID]
		if !ok {
			return nil, fmt.Errorf(
				"after tool messages: replacement missing tool id %q",
				msg.ToolID,
			)
		}
		choices = append(choices, replaceChoiceToolMessage(choice, replacement))
		delete(byID, msg.ToolID)
	}
	for toolID := range byID {
		return nil, fmt.Errorf(
			"after tool messages: replacement contains unknown tool id %q",
			toolID,
		)
	}
	return choices, nil
}

func replaceChoiceToolMessage(choice model.Choice, msg model.Message) model.Choice {
	updated := choice
	if updated.Message.ToolID != "" {
		updated.Message = msg
	}
	if updated.Delta.ToolID != "" {
		updated.Delta = msg
	}
	if updated.Message.ToolID == "" && updated.Delta.ToolID == "" {
		updated.Message = msg
	}
	return updated
}

func toolChoiceIndexByID(choices []model.Choice) map[string]int {
	out := make(map[string]int, len(choices))
	for _, choice := range choices {
		msg := choice.Message
		if msg.ToolID == "" && choice.Delta.ToolID != "" {
			msg = choice.Delta
		}
		if msg.ToolID == "" {
			continue
		}
		out[msg.ToolID] = choice.Index
	}
	return out
}

func cloneModelMessages(messages []model.Message) []model.Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]model.Message, len(messages))
	copy(out, messages)
	return out
}

// executeSingleToolCallSequential runs one tool call and returns its event.
func (p *FunctionCallResponseProcessor) executeSingleToolCallSequential(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
	index int,
	toolCall model.ToolCall,
) (*event.Event, error) {
	result, err := p.executeSingleToolCallSequentialResult(
		ctx,
		invocation,
		llmResponse,
		tools,
		eventChan,
		index,
		toolCall,
	)
	if result.event == nil {
		return nil, err
	}
	toolEvents := p.attachStateDeltaToToolResults(
		ctx,
		invocation,
		[]toolResult{result},
	)
	if len(toolEvents) == 0 {
		return nil, err
	}
	return toolEvents[0], err
}

func (p *FunctionCallResponseProcessor) executeSingleToolCallSequentialResult(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
	index int,
	toolCall model.ToolCall,
) (toolResult, error) {
	tools = executionToolsForCall(ctx, toolCall, tools)
	ctx, span, startedSpan := itrace.StartSpan(ctx, invocation, itelemetry.NewExecuteToolSpanName(toolCall.Function.Name))
	if startedSpan {
		defer span.End()
	}
	startTime := time.Now()
	ctx = withNativeProviderDataToolCallArgs(ctx, responseToolCallProviderData(llmResponse))
	execution, err := p.executeToolCall(
		ctx,
		invocation,
		toolCall,
		tools,
		index,
		eventChan,
	)
	ctx = execution.ctx
	choices := execution.choices
	modifiedArgs := execution.modifiedArgs
	traceError := toolTraceError(err)
	unstarted := execution.argumentsRejected || isToolAdmissionError(err)
	var returnErr error
	if err != nil {
		choice := p.createErrorChoice(index, toolCall.ID, err.Error())
		choices = []model.Choice{*choice}
		if !execution.shouldIgnoreError {
			returnErr = err
		}
	}
	toolEvent := p.buildToolCallResponseEvent(
		ctx,
		invocation,
		llmResponse,
		choices,
		tools,
		toolCall,
		index,
		modifiedArgs,
		execution.skipSummarization,
	)
	if toolEvent == nil {
		return toolResult{
			index:      index,
			toolArgs:   modifiedArgs,
			toolName:   toolCall.Function.Name,
			traceError: traceError,
		}, nil
	}
	decl := p.lookupDeclaration(tools, toolCall.Function.Name)
	// The pollution marker means the session consumed external context. When
	// rendering the result fails, the session records the error message rather
	// than the tool output, so nothing external entered the conversation.
	if err == nil && !shouldSkipToolStateDelta(ctx) {
		markSessionAutoMemoryPolluted(
			invocation,
			toolEvent,
			tools[toolCall.Function.Name],
			toolCall.Function.Name,
		)
	}
	var stateDelta *toolEventStateDelta
	// A failure raised after the result was produced, such as a result
	// formatter error, only prevents the framework from rendering it. Any
	// session-state effects already committed must still be recorded.
	if err == nil || execution.resultProduced {
		stateDelta = p.buildToolEventStateDelta(
			ctx,
			invocation,
			modifiedArgs,
			choices,
			execution.stateDeltaInput,
		)
	}

	var (
		sess      = &session.Session{}
		modelName string
		agentName string
	)
	if invocation != nil {
		if invocation.Session != nil {
			sess = invocation.Session
		}
		if invocation.Model != nil {
			modelName = invocation.Model.Info().Name
		}
		if invocation.AgentName != "" {
			agentName = invocation.AgentName
		}
	}

	if startedSpan {
		itelemetry.TraceToolCall(span, sess, decl, modifiedArgs, toolEvent, err)
	}
	itelemetry.ReportExecuteToolMetrics(ctx, itelemetry.ExecuteToolAttributes{
		RequestModelName: modelName,
		ToolName:         toolCall.Function.Name,
		AppName:          sess.AppName,
		UserID:           sess.UserID,
		SessionID:        sess.ID,
		AgentName:        agentName,
		Error:            err,
	}, time.Since(startTime))
	return toolResult{
		index:      index,
		event:      toolEvent,
		stateDelta: stateDelta,
		toolArgs:   modifiedArgs,
		toolName:   toolCall.Function.Name,
		traceError: traceError,
		unstarted:  unstarted,
	}, returnErr
}

func markSessionAutoMemoryPolluted(
	invocation *agent.Invocation,
	ev *event.Event,
	tl tool.Tool,
	toolName string,
) {
	if !toolPollutesAutoMemory(tl, toolName) {
		return
	}
	value := []byte(memory.MemoryModePolluted)
	if invocation != nil && invocation.Session != nil {
		invocation.Session.SetState(memory.SessionStateKeyMemoryMode, value)
	}
	if ev != nil {
		if ev.StateDelta == nil {
			ev.StateDelta = make(map[string][]byte)
		}
		ev.StateDelta[memory.SessionStateKeyMemoryMode] = value
	}
}

func toolPollutesAutoMemory(tl tool.Tool, name string) bool {
	if toolCapabilityPollutesAutoMemory(tl) {
		return true
	}
	return toolNamePollutesAutoMemory(name)
}

func toolCapabilityPollutesAutoMemory(tl tool.Tool) bool {
	for tl != nil {
		if source, ok := tl.(autoMemoryPollutionSource); ok && source.PollutesAutoMemory() {
			return true
		}
		wrapper, ok := tl.(originalToolProvider)
		if !ok {
			return false
		}
		original := wrapper.Original()
		if original == nil || original == tl {
			return false
		}
		tl = original
	}
	return false
}

func toolNamePollutesAutoMemory(name string) bool {
	switch name {
	case knowledgeSearchToolName, knowledgeSearchWithAgenticFilterName:
		return true
	default:
		return strings.HasSuffix(name, knowledgeSearchToolNameSuffix) ||
			strings.HasSuffix(name, knowledgeSearchWithAgenticFilterNameSuffix)
	}
}

// executeToolCallsInParallel runs multiple tool calls concurrently and merges
// their results into a single event.
//
// Concurrency model: each tool call is dispatched on its own goroutine via an
// [errgroup.Group]. The group ctx is derived from the parent ctx so that a
// parent-side cancellation (e.g. agent timeout) cancels every sibling
// immediately. When a sibling reports a *critical* (non-ignorable) tool
// execution error, the group ctx is also cancelled and the remaining
// siblings observe `ctx.Done()` and stop early instead of burning compute on
// work whose result will never be consumed. Panics inside a tool execution
// are recovered locally and surfaced as a tool error in the merged response;
// they do NOT cancel sibling goroutines. Normal tool errors that callbacks
// flag as "ignorable" are likewise non-cancelling.
func (p *FunctionCallResponseProcessor) executeToolCallsInParallel(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	toolCalls []model.ToolCall,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
) (*event.Event, []toolResult, error) {
	resultChan, wait := p.startParallelToolCalls(
		ctx,
		invocation,
		llmResponse,
		toolCalls,
		tools,
		eventChan,
		false,
	)

	// Drain results in arrival order, preserving slot index. Use the
	// parent ctx (not gctx) here: gctx is cancelled automatically when
	// errgroup.Wait returns, so reading on gctx would race with the normal
	// "all siblings done, channel closed" path and falsely report a
	// cancellation on every successful run. The parent ctx is the right
	// signal for "the caller has abandoned this work".
	toolResults, drainErr := p.collectParallelToolResults(
		ctx, resultChan, len(toolCalls),
	)

	// Read the first critical sibling error from the group; prefer it over
	// the collector's view because it carries the causal failure (the
	// collector typically just sees ctx.Done()). Because startParallelToolCalls
	// closes resultChan before signaling waitDone, draining any buffered
	// results after wait() deterministically retains completed tool results
	// even when ctx was cancelled mid-collection.
	waitErr := wait()
	toolResults, residualErr := p.mergeRemainingParallelToolResults(
		ctx, toolResults, resultChan, len(toolCalls),
	)
	err := firstNonNilErr(waitErr, drainErr, residualErr)
	if isParallelCancellationError(err) {
		// Parallel cancellation discards the batch event; do not finalize
		// StateDelta or run post-tool-result hooks for an abandoned round.
		return nil, toolResults, err
	}

	toolCallResponsesEvents := p.attachStateDeltaToToolResults(
		ctx,
		invocation,
		toolResults,
	)
	if len(toolCallResponsesEvents) == 0 && invocation != nil {
		for _, tc := range toolCalls {
			tl, ok := executionToolForCall(ctx, tc, tools)
			if ok && !invocation.RunOptions.ShouldExecuteTool(ctx, tl) {
				return nil, toolResults, nil
			}
		}
	}
	mergedEvent := p.buildMergedParallelEvent(
		ctx, invocation, llmResponse, tools, toolCalls, toolResults,
		toolCallResponsesEvents,
	)
	return mergedEvent, toolResults, err
}

// startParallelToolCalls dispatches one worker per call and closes the result
// channel after every worker exits and before wait() returns, so callers can
// drain results while workers run and safely drain any remaining buffered
// results after wait() completes.
func (p *FunctionCallResponseProcessor) startParallelToolCalls(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	toolCalls []model.ToolCall,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
	perToolCallResultEvents bool,
) (<-chan toolResult, func() error) {
	resultChan := make(chan toolResult, len(toolCalls))
	g, gctx := errgroup.WithContext(ctx)
	parallelInvocation := invocation
	if perToolCallResultEvents && invocation != nil {
		// Snapshot the shared session before workers start. Per-worker clones
		// then read this immutable baseline instead of racing with result
		// events persisted by faster siblings.
		parallelInvocation = newParallelInvocationView(invocation)
	}
	for i, toolCall := range toolCalls {
		i, toolCall := i, toolCall
		g.Go(func() error {
			runCtx := agent.CloneContext(gctx)
			runInv := parallelInvocation
			if parallelInvocation != nil {
				runInv = newParallelInvocationView(parallelInvocation)
				if runCtx == nil {
					runCtx = context.Background()
				}
				runCtx = agent.NewInvocationContext(runCtx, runInv)
			}
			return p.runParallelToolCall(
				runCtx,
				runInv,
				llmResponse,
				tools,
				eventChan,
				resultChan,
				perToolCallResultEvents,
				i,
				toolCall,
			)
		})
	}
	waitDone := make(chan error, 1)
	go func() {
		err := g.Wait()
		close(resultChan)
		waitDone <- err
	}()
	return resultChan, func() error { return <-waitDone }
}

// firstNonNilErr returns the first non-nil error from its arguments, in
// order. Used to prefer the group-level critical error (which carries the
// causal failure) over a derived collector error.
func firstNonNilErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// runParallelToolCall executes one tool call and reports the result.
//
// The returned error is non-nil only when the failure is critical enough
// that sibling goroutines should be cancelled — i.e. the underlying call
// returned a non-ignorable error. All other outcomes — successes, ignorable
// errors, and recovered panics — return nil so the errgroup keeps remaining
// siblings running. The same "critical" classification is also propagated
// through toolResult.err so it flows into the merged event as before.
func (p *FunctionCallResponseProcessor) runParallelToolCall(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
	eventChan chan<- *event.Event,
	resultChan chan<- toolResult,
	preserveResultOnCancellation bool,
	index int,
	tc model.ToolCall,
) (rerr error) {
	tools = executionToolsForCall(ctx, tc, tools)
	toolArgs := tc.Function.Arguments
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, executingToolArgsContextKey{}, &toolArgs)
	// Publication belongs to the worker lifetime. A callback can replace the
	// execution context without cancelling delivery of an already-built result
	// or keeping publication alive after the worker is cancelled. Buffered
	// resultChan sends from startParallelToolCalls always complete immediately
	// in sendToolResult; preserveResultOnCancellation only prevents blocking
	// sends on an unbuffered or full channel from aborting on cancellation.
	resultCtx := ctx
	sendResult := func(result toolResult) {
		sendCtx := resultCtx
		if preserveResultOnCancellation {
			sendCtx = context.WithoutCancel(sendCtx)
		}
		p.sendToolResult(sendCtx, resultChan, result)
	}
	// Recover from panics to avoid breaking sibling goroutines. Panics are
	// surfaced as a tool error in the merged response (no sibling cancel).
	defer func() {
		if r := recover(); r != nil {
			log.ErrorfContext(
				ctx,
				log.PanicPrefix+" Tool execution panic for %s (index: %d, ID: %s, agent: %s): %v",
				tc.Function.Name,
				index,
				tc.ID,
				invocation.AgentName,
				r,
			)
			traceError := fmt.Sprintf("tool execution panic: %v", r)
			errorChoice := p.createErrorChoice(index, tc.ID, traceError)
			errorChoice.Message.ToolName = tc.Function.Name
			errorEvent := newToolCallResponseEvent(
				invocation, llmResponse, []model.Choice{*errorChoice},
			)
			annotateToolCallArgs(errorEvent, tc, toolArgs)
			if tc.Function.Name == transfer.TransferToolName {
				errorEvent.Tag = event.TransferTag
			}
			sendResult(toolResult{
				index:      index,
				event:      errorEvent,
				toolArgs:   toolArgs,
				toolName:   tc.Function.Name,
				traceError: traceError,
			})
			// Recovered panic — do NOT cancel siblings.
			rerr = nil
		}
	}()
	// Trace the tool execution for observability.
	ctx, span, startedSpan := itrace.StartSpan(ctx, invocation, itelemetry.NewExecuteToolSpanName(tc.Function.Name))
	if startedSpan {
		defer span.End()
	}
	startTime := time.Now()
	ctx = withNativeProviderDataToolCallArgs(ctx, responseToolCallProviderData(llmResponse))
	// Execute the tool (streamable or callable) with callbacks.
	execution, err := p.executeToolCall(
		ctx,
		invocation,
		tc,
		tools,
		index,
		eventChan,
	)
	ctx = execution.ctx
	choices := execution.choices
	modifiedArgs := execution.modifiedArgs
	toolArgs = modifiedArgs
	// Handle errors based on whether they are ignorable or critical.
	if err != nil {
		log.ErrorfContext(
			ctx,
			"Tool execution error for %s (index: %d, ID: %s, agent: %s): %v",
			tc.Function.Name,
			index,
			tc.ID,
			invocation.AgentName,
			err,
		)
		errorChoice := p.createErrorChoice(
			index, tc.ID, fmt.Sprintf("tool execution error: %v", err),
		)
		errorChoice.Message.ToolName = tc.Function.Name
		errorChoices := []model.Choice{*errorChoice}
		errorEvent := newToolCallResponseEvent(
			invocation, llmResponse, errorChoices,
		)
		annotateToolCallArgs(errorEvent, tc, modifiedArgs)
		errorEvent = p.decorateToolCallResponseEvent(
			errorEvent,
			tools,
			tc,
			execution.skipSummarization,
			!shouldSkipToolSkipSummarization(ctx),
		)
		// A failure raised after the result was produced, such as a result
		// formatter error, only prevents the framework from rendering it. Any
		// session-state effects already committed must still be recorded,
		// matching sequential execution. The pollution marker stays out of
		// this branch for the same reason it does there: the session records
		// the error message, not the tool output.
		var stateDelta *toolEventStateDelta
		if execution.resultProduced {
			stateDelta = p.buildToolEventStateDelta(
				ctx,
				invocation,
				modifiedArgs,
				errorChoices,
				execution.stateDeltaInput,
			)
		}
		// Only propagate the error if it's not ignorable (e.g., stop errors)
		var returnErr error
		if !execution.shouldIgnoreError {
			returnErr = err
		}
		sendResult(toolResult{
			index:      index,
			event:      errorEvent,
			err:        returnErr,
			stateDelta: stateDelta,
			toolArgs:   modifiedArgs,
			toolName:   tc.Function.Name,
			traceError: toolTraceError(err),
			unstarted:  execution.argumentsRejected || isToolAdmissionError(err),
		})
		// Return the critical error so the errgroup cancels siblings.
		// Ignorable errors return nil here and travel only via toolResult.err.
		return returnErr
	}

	// No error and at least one choice means we have tool result messages.
	toolCallResponseEvent := p.buildToolCallResponseEvent(
		ctx,
		invocation,
		llmResponse,
		choices,
		tools,
		tc,
		index,
		modifiedArgs,
		execution.skipSummarization,
	)
	if toolCallResponseEvent == nil {
		sendResult(toolResult{
			index:    index,
			toolArgs: modifiedArgs,
			toolName: tc.Function.Name,
		})
		return nil
	}
	// Include declaration for telemetry even when tool is missing.
	decl := p.lookupDeclaration(tools, tc.Function.Name)

	var (
		sess      = &session.Session{}
		modelName string
		agentName string
	)
	if invocation != nil {
		if invocation.Session != nil {
			sess = invocation.Session
		}
		if invocation.Model != nil {
			modelName = invocation.Model.Info().Name
		}
		if invocation.AgentName != "" {
			agentName = invocation.AgentName
		}
	}
	if !shouldSkipToolStateDelta(ctx) {
		markSessionAutoMemoryPolluted(
			invocation,
			toolCallResponseEvent,
			tools[tc.Function.Name],
			tc.Function.Name,
		)
	}
	stateDelta := p.buildToolEventStateDelta(
		ctx,
		invocation,
		modifiedArgs,
		choices,
		execution.stateDeltaInput,
	)
	if startedSpan {
		itelemetry.TraceToolCall(span, sess, decl, modifiedArgs, toolCallResponseEvent, err)
	}
	itelemetry.ReportExecuteToolMetrics(ctx, itelemetry.ExecuteToolAttributes{
		RequestModelName: modelName,
		ToolName:         tc.Function.Name,
		AppName:          sess.AppName,
		UserID:           sess.UserID,
		SessionID:        sess.ID,
		AgentName:        agentName,
		Error:            err,
	}, time.Since(startTime))
	// Send result back to aggregator.
	sendResult(toolResult{
		index:      index,
		event:      toolCallResponseEvent,
		stateDelta: stateDelta,
		toolArgs:   modifiedArgs,
		toolName:   tc.Function.Name,
	})
	return nil
}

func (p *FunctionCallResponseProcessor) buildToolCallResponseEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	choices []model.Choice,
	tools map[string]tool.Tool,
	toolCall model.ToolCall,
	index int,
	toolArgs []byte,
	skipSummarization bool,
) *event.Event {
	if len(choices) == 0 {
		if !skipSummarization {
			return nil
		}
		return p.decorateToolCallResponseEvent(
			newMinimalToolCallResponseEvent(
				invocation,
				llmResponse,
				toolCall,
				index,
				toolArgs,
			),
			tools,
			toolCall,
			skipSummarization,
			!shouldSkipToolSkipSummarization(ctx),
		)
	}
	annotateToolChoicesWithName(choices, toolCall.Function.Name)
	ev := newToolCallResponseEvent(invocation, llmResponse, choices)
	annotateToolCallArgs(ev, toolCall, toolArgs)
	return p.decorateToolCallResponseEvent(
		ev,
		tools,
		toolCall,
		skipSummarization,
		!shouldSkipToolSkipSummarization(ctx),
	)
}

func annotateToolChoicesWithName(choices []model.Choice, toolName string) {
	for i := range choices {
		if choices[i].Message.Role == model.RoleTool &&
			choices[i].Message.ToolName == "" {
			choices[i].Message.ToolName = toolName
		}
	}
}

func annotateToolCallArgs(
	ev *event.Event,
	toolCall model.ToolCall,
	toolArgs []byte,
) {
	if toolArgs == nil {
		toolArgs = toolCall.Function.Arguments
	}
	if err := setToolCallArgs(ev, toolCall.ID, toolArgs); err != nil {
		log.Warnf("Failed to set tool call args extension: %v", err)
	}
}

func setToolCallArgs(
	ev *event.Event,
	toolCallID string,
	toolArgs []byte,
) error {
	if ev == nil || toolCallID == "" {
		return nil
	}
	args, _, err := event.GetExtension[map[string]string](
		ev,
		event.ToolCallArgsExtensionKey,
	)
	if err != nil {
		return err
	}
	if args == nil {
		args = make(map[string]string)
	}
	args[toolCallID] = string(toolArgs)
	return event.SetExtension(
		ev,
		event.ToolCallArgsExtensionKey,
		args,
	)
}

func (p *FunctionCallResponseProcessor) decorateToolCallResponseEvent(
	ev *event.Event,
	tools map[string]tool.Tool,
	toolCall model.ToolCall,
	skipSummarization bool,
	allowToolSkipSummarization bool,
) *event.Event {
	if ev == nil {
		return nil
	}
	if toolCall.Function.Name == transfer.TransferToolName {
		ev.Tag = event.TransferTag
	}
	if tl, ok := tools[toolCall.Function.Name]; ok {
		p.annotateSkipSummarization(
			ev,
			tl,
			skipSummarization,
			allowToolSkipSummarization,
		)
	} else if skipSummarization {
		markSkipSummarization(ev)
	}
	return ev
}

type stateDeltaProvider interface {
	StateDelta(string, []byte, []byte) map[string][]byte
}

type invocationStateDeltaProvider interface {
	StateDeltaForInvocation(
		*agent.Invocation,
		string,
		[]byte,
		[]byte,
	) map[string][]byte
}

type resultFormatterProvider interface {
	ResultFormatter() resultformat.Formatter
}

func resultFormatterForTool(tl tool.Tool) resultformat.Formatter {
	provider, ok := itool.ResolveSemantic(tl).(resultFormatterProvider)
	if !ok {
		return nil
	}
	return provider.ResultFormatter()
}

// toolProvidesStateDelta reports whether the resolved semantic tool provides a
// state-delta hook.
func toolProvidesStateDelta(tl tool.Tool) bool {
	semantic := itool.ResolveSemantic(tl)
	if _, ok := semantic.(invocationStateDeltaProvider); ok {
		return true
	}
	_, ok := semantic.(stateDeltaProvider)
	return ok
}

// marshalStateDeltaInput serializes the final tool result for an existing
// StateDelta provider. A custom formatter may support values that JSON cannot,
// so both marshal errors and panics must fail the tool response explicitly.
func marshalStateDeltaInput(result any) (b []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("marshal state delta input panic: %v", r)
		}
	}()
	return marshalJSONNoHTMLEscape(result)
}

// stateDeltaInputAfterOverride returns the content consumed by the tool state
// protocol. legacy is the raw tool result serialized as JSON, so content
// conversion and formatters never redefine the state protocol.
// A ToolResultMessages callback that rewrites Message.Content owns that
// protocol, as it always has; changes to ContentParts alone do not redefine
// the state protocol.
func stateDeltaInputAfterOverride(
	legacy []byte,
	defaultMsg model.Message,
	choices []model.Choice,
) []byte {
	if legacy == nil || len(choices) == 0 {
		return legacy
	}
	if choices[0].Message.Content == defaultMsg.Content {
		return legacy
	}
	return []byte(choices[0].Message.Content)
}

// attachStateDelta copies a tool-provided state delta using the raw result JSON
// unless a ToolResultMessages callback rewrites the content.
func (p *FunctionCallResponseProcessor) attachStateDelta(
	inv *agent.Invocation,
	tl tool.Tool,
	args []byte,
	stateDeltaInput []byte,
	choice *model.Choice,
	ev *event.Event,
) {
	if tl == nil || choice == nil || ev == nil || stateDeltaInput == nil {
		return
	}
	toolCallID := choice.Message.ToolID

	var delta map[string][]byte
	providerTool := itool.ResolveSemantic(tl)
	if isdp, ok := providerTool.(invocationStateDeltaProvider); ok {
		delta = isdp.StateDeltaForInvocation(inv, toolCallID, args, stateDeltaInput)
	} else if sdp, ok := providerTool.(stateDeltaProvider); ok {
		delta = sdp.StateDelta(toolCallID, args, stateDeltaInput)
	} else {
		return
	}
	if len(delta) == 0 {
		return
	}
	if ev.StateDelta == nil {
		ev.StateDelta = map[string][]byte{}
	}
	for k, v := range delta {
		ev.StateDelta[k] = v
	}
}

// annotateSkipSummarization marks an event to skip outer summarization.
func (p *FunctionCallResponseProcessor) annotateSkipSummarization(
	ev *event.Event,
	tl tool.Tool,
	dynamic bool,
	allowToolPreference bool,
) {
	if dynamic || (allowToolPreference && toolPrefersSkipSummarization(tl)) {
		markSkipSummarization(ev)
	}
}

func (p *FunctionCallResponseProcessor) buildToolEventStateDelta(
	ctx context.Context,
	invocation *agent.Invocation,
	args []byte,
	choices []model.Choice,
	stateDeltaInput []byte,
) *toolEventStateDelta {
	if len(choices) == 0 ||
		hasSyntheticStateOnlyToolChoice(ctx) ||
		shouldSkipToolStateDelta(ctx) ||
		stateDeltaInput == nil {
		return nil
	}
	tl, ok := resolvedToolFromContext(ctx)
	if !ok {
		return nil
	}
	stateDeltaInv := newStateDeltaSnapshot(ctx, invocation)
	return &toolEventStateDelta{
		tool:            tl,
		invocation:      stateDeltaInv,
		sessionBaseline: stateDeltaSessionBaseline(ctx),
		args:            args,
		choice:          choices[0],
		stateDeltaInput: stateDeltaInput,
	}
}

func newStateDeltaSnapshot(
	ctx context.Context,
	invocation *agent.Invocation,
) *agent.Invocation {
	if ctx == nil {
		return cloneStateDeltaSession(invocationView(invocation))
	}
	ctxInv, hasCtxInv := agent.InvocationFromContext(ctx)
	if !hasCtxInv || ctxInv == nil {
		return cloneStateDeltaSession(invocationView(invocation))
	}
	if invocation == nil || ctxInv == invocation {
		return cloneStateDeltaSession(invocationView(ctxInv))
	}
	view := ctxInv.View()
	preserveStateDeltaInvocationDefaults(view, invocation)
	return cloneStateDeltaSession(view)
}

func newParallelInvocationView(
	invocation *agent.Invocation,
) *agent.Invocation {
	return cloneStateDeltaSession(invocationView(invocation))
}

func invocationView(invocation *agent.Invocation) *agent.Invocation {
	if invocation == nil {
		return nil
	}
	return invocation.View()
}

func cloneStateDeltaSession(invocation *agent.Invocation) *agent.Invocation {
	if invocation != nil && invocation.Session != nil {
		invocation.Session = invocation.Session.Clone()
	}
	return invocation
}

func withStateDeltaSessionBaseline(
	ctx context.Context,
	invocation *agent.Invocation,
) context.Context {
	if ctx == nil {
		return nil
	}
	var baseline session.StateMap
	baselineSession := stateDeltaBaselineSession(ctx, invocation)
	if baselineSession != nil {
		baseline = baselineSession.SnapshotState()
	}
	return context.WithValue(
		ctx,
		stateDeltaSessionBaselineContextKey{},
		baseline,
	)
}

func stateDeltaBaselineSession(
	ctx context.Context,
	invocation *agent.Invocation,
) *session.Session {
	if ctx != nil {
		if ctxInv, ok := agent.InvocationFromContext(ctx); ok &&
			ctxInv != nil &&
			ctxInv.Session != nil {
			return ctxInv.Session
		}
	}
	if invocation == nil {
		return nil
	}
	return invocation.Session
}

func stateDeltaSessionBaseline(ctx context.Context) session.StateMap {
	if ctx == nil {
		return nil
	}
	baseline, _ := ctx.Value(
		stateDeltaSessionBaselineContextKey{},
	).(session.StateMap)
	return baseline
}

func preserveStateDeltaInvocationDefaults(
	view *agent.Invocation,
	base *agent.Invocation,
) {
	if view == nil || base == nil {
		return
	}
	view.Agent = base.Agent
	view.AgentName = base.AgentName
	view.InvocationID = base.InvocationID
	view.Branch = base.Branch
	view.Model = base.Model
	view.Message = base.Message
	view.RunOptions = base.RunOptions
	view.TransferInfo = base.TransferInfo
	view.Plugins = base.Plugins
	view.StructuredOutput = base.StructuredOutput
	view.StructuredOutputType = base.StructuredOutputType
	view.MemoryService = base.MemoryService
	view.MemoryReader = base.MemoryReader
	view.ArtifactService = base.ArtifactService
	view.MaxLLMCalls = base.MaxLLMCalls
	view.MaxToolIterations = base.MaxToolIterations
	if view.Session == nil {
		view.Session = base.Session
	}
	if view.SessionService == nil {
		view.SessionService = base.SessionService
	}
}

func newStateDeltaInvocationView(
	invocation *agent.Invocation,
) *agent.Invocation {
	if invocation == nil {
		return nil
	}
	view := invocation.View()
	if invocation.Session != nil {
		view.Session = invocation.Session.Clone()
	}
	return view
}

func withResolvedToolContext(
	ctx context.Context,
	tl tool.Tool,
) context.Context {
	if ctx == nil || tl == nil {
		return ctx
	}
	return context.WithValue(ctx, resolvedToolContextKey{}, tl)
}

func resolvedToolFromContext(ctx context.Context) (tool.Tool, bool) {
	if ctx == nil {
		return nil, false
	}
	tl, ok := ctx.Value(resolvedToolContextKey{}).(tool.Tool)
	return tl, ok
}

func withSkippedToolStateDelta(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, skipToolStateDeltaContextKey{}, true)
}

func shouldSkipToolStateDelta(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	skip, _ := ctx.Value(skipToolStateDeltaContextKey{}).(bool)
	return skip
}

func withSkippedToolSkipSummarization(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, skipToolSkipSummarizationContextKey{}, true)
}

func shouldSkipToolSkipSummarization(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	skip, _ := ctx.Value(skipToolSkipSummarizationContextKey{}).(bool)
	return skip
}

func (p *FunctionCallResponseProcessor) attachStateDeltaToToolResults(
	ctx context.Context,
	invocation *agent.Invocation,
	results []toolResult,
) []*event.Event {
	var priorStateDelta []*event.Event
	events := make([]*event.Event, 0, len(results))
	for i := 0; i < len(results); i++ {
		result := results[i]
		if result.event == nil {
			continue
		}
		if result.stateDelta != nil {
			stateDeltaInv := stateDeltaInvocationView(
				invocation,
				result.stateDelta,
			)
			if stateDeltaInv != nil && stateDeltaInv.Session != nil {
				applyPriorStateDeltas(
					stateDeltaInv.Session,
					result.stateDelta.sessionBaseline,
					priorStateDelta,
				)
			}
			p.attachStateDelta(
				stateDeltaInv,
				result.stateDelta.tool,
				result.stateDelta.args,
				result.stateDelta.stateDeltaInput,
				&result.stateDelta.choice,
				result.event,
			)
		}
		if !result.unstarted {
			p.runPostToolResultHooks(ctx, invocation, result.event)
		}
		if len(result.event.StateDelta) > 0 {
			priorStateDelta = append(
				priorStateDelta,
				result.event,
			)
		}
		events = append(events, result.event)
	}
	return events
}

func (p *FunctionCallResponseProcessor) runPostToolResultHooks(
	ctx context.Context,
	invocation *agent.Invocation,
	ev *event.Event,
) {
	for _, hook := range p.postToolResultHooks {
		hook(ctx, invocation, ev)
	}
}

func applyPriorStateDeltas(
	sess *session.Session,
	baseline session.StateMap,
	events []*event.Event,
) {
	if sess == nil || len(events) == 0 {
		return
	}
	changed := changedSessionKeys(baseline, sess.SnapshotState())
	for i := 0; i < len(events); i++ {
		applyReplayableStateDelta(sess, changed, events[i])
	}
}

func changedSessionKeys(
	baseline session.StateMap,
	current session.StateMap,
) map[string]bool {
	changed := map[string]bool{}
	for key, currentValue := range current {
		baselineValue, ok := baseline[key]
		if !ok || !bytes.Equal(currentValue, baselineValue) {
			changed[key] = true
		}
	}
	for key := range baseline {
		if _, ok := current[key]; !ok {
			changed[key] = true
		}
	}
	return changed
}

func applyReplayableStateDelta(
	sess *session.Session,
	changed map[string]bool,
	e *event.Event,
) {
	if e == nil {
		return
	}
	for key, value := range e.StateDelta {
		if changed[key] {
			continue
		}
		sess.SetState(key, value)
	}
}

func stateDeltaInvocationView(
	invocation *agent.Invocation,
	stateDelta *toolEventStateDelta,
) *agent.Invocation {
	if stateDelta != nil && stateDelta.invocation != nil {
		return stateDelta.invocation.View()
	}
	return newStateDeltaInvocationView(invocation)
}

// lookupDeclaration returns a declaration or a safe placeholder.
func (p *FunctionCallResponseProcessor) lookupDeclaration(
	tools map[string]tool.Tool, name string,
) *tool.Declaration {
	if tl, ok := tools[name]; ok {
		return tl.Declaration()
	}
	return &tool.Declaration{Name: "<not found>", Description: "<not found>"}
}

// sendToolResult delivers res immediately when ch has capacity, and otherwise
// avoids blocking once ctx is cancelled.
func (p *FunctionCallResponseProcessor) sendToolResult(
	ctx context.Context, ch chan<- toolResult, res toolResult,
) {
	select {
	case ch <- res:
		return
	default:
	}
	select {
	case ch <- res:
	case <-ctx.Done():
	}
}

// buildMergedParallelEvent merges child tool events or builds minimal choices.
func (p *FunctionCallResponseProcessor) buildMergedParallelEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	llmResponse *model.Response,
	tools map[string]tool.Tool,
	toolCalls []model.ToolCall,
	toolResults []toolResult,
	toolCallEvents []*event.Event,
) *event.Event {
	toolArgsByIndex := make(map[int][]byte, len(toolResults))
	for _, result := range toolResults {
		if result.index >= 0 && result.index < len(toolCalls) &&
			result.toolArgs != nil {
			toolArgsByIndex[result.index] = result.toolArgs
		}
	}

	var mergedEvent *event.Event
	if len(toolCallEvents) == 0 {
		minimal := make([]model.Choice, 0, len(toolCalls))
		for i, tc := range toolCalls {
			minimal = append(minimal, newMinimalToolChoice(tc, i))
		}
		mergedEvent = newToolCallResponseEvent(invocation, llmResponse, minimal)
		for _, tc := range toolCalls {
			if tl, ok := executionToolForCall(ctx, tc, tools); ok &&
				toolPrefersSkipSummarization(tl) {
				markSkipSummarization(mergedEvent)
				break
			}
		}
	} else {
		mergedEvent = mergeParallelToolCallResponseEvents(toolCallEvents)
	}
	if err := setMergedToolCallArgs(mergedEvent, toolCalls, toolArgsByIndex); err != nil {
		log.Warnf("Failed to set tool call args extension: %v", err)
	}
	if len(toolCallEvents) > 1 {
		_, span, startedSpan := itrace.StartSpan(
			ctx,
			invocation,
			itelemetry.NewExecuteToolSpanName(itelemetry.ToolNameMergedTools),
		)
		if startedSpan {
			itelemetry.TraceMergedToolCalls(span, mergedEvent)
			span.End()
		}
	}
	return mergedEvent
}

// setMergedToolCallArgs updates the batch extension in one decode/encode pass.
// Calling setToolCallArgs per call repeatedly serializes the growing batch.
func setMergedToolCallArgs(
	ev *event.Event,
	toolCalls []model.ToolCall,
	toolArgsByIndex map[int][]byte,
) error {
	if ev == nil {
		return nil
	}
	var args map[string]string
	for i, tc := range toolCalls {
		if tc.ID == "" {
			continue
		}
		if args == nil {
			var err error
			args, _, err = event.GetExtension[map[string]string](ev, event.ToolCallArgsExtensionKey)
			if err != nil {
				return err
			}
			if args == nil {
				args = make(map[string]string, len(toolCalls))
			}
		}
		toolArgs := toolArgsByIndex[i]
		if toolArgs == nil {
			toolArgs = tc.Function.Arguments
		}
		args[tc.ID] = string(toolArgs)
	}
	if args == nil {
		return nil
	}
	return event.SetExtension(ev, event.ToolCallArgsExtensionKey, args)
}

// executeToolCall executes a single tool call.
// Parameters:
//   - ctx: context for cancellation and tracing
//   - invocation: agent invocation context containing agent name, model info, etc.
//   - toolCall: the tool call to execute, including function name and arguments
//   - tools: map of available tools by name
//   - index: index of this tool call in the batch (for error reporting)
//   - eventChan: channel for emitting events during execution
func (p *FunctionCallResponseProcessor) executeToolCall(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	tools map[string]tool.Tool,
	index int,
	eventChan chan<- *event.Event,
) (toolCallExecution, error) {
	execution := toolCallExecution{
		ctx:          ctx,
		modifiedArgs: toolCall.Function.Arguments,
	}
	// Reject cancelled work before resolving targets or waiting for capacity.
	if err := ctx.Err(); err != nil {
		return execution, admissionError(err)
	}
	originalName := toolCall.Function.Name
	toolCall, tl, shouldIgnoreError, err := p.resolveToolCallTarget(ctx, invocation, toolCall, tools)
	execution.shouldIgnoreError = shouldIgnoreError
	if err != nil || tl == nil {
		execution.modifiedArgs = toolCall.Function.Arguments
		return execution, admissionErrorForContext(ctx, err)
	}
	// Check the original, not compatibility-remapped arguments. Reject only
	// this locally-owned call; do not enter a tool, callback, or tool retry.
	if argErr := responseshistory.CheckLocalCallArguments(toolCallArgsOriginFromContext(ctx).protocol,
		originalName, execution.modifiedArgs); argErr != nil {
		execution.argumentsRejected = true
		execution.shouldIgnoreError = true
		execution.ctx = withSkippedToolSkipSummarization(ctx)
		return execution, argErr
	}
	execution.modifiedArgs = toolCall.Function.Arguments
	release, err := acquireToolCapacity(ctx, toolCall.Function.Name)
	if err != nil {
		return execution, admissionError(err)
	}
	defer release()

	log.DebugfContext(
		ctx,
		"Executing tool %s with args: %s",
		toolCall.Function.Name,
		string(toolCall.Function.Arguments),
	)

	// Execute the tool with callbacks.
	ctx, result, modifiedArgs, suppressDefaultToolMessage,
		skipSummarization, err := p.executeToolWithCallbacks(
		ctx,
		invocation,
		toolCall,
		tl,
		eventChan,
	)
	ctx = withResolvedToolContext(ctx, tl)
	execution.ctx = ctx
	execution.modifiedArgs = modifiedArgs
	execution.skipSummarization = skipSummarization
	// Admission failures stop the batch; errors from attempted tools retain
	// their existing result-message behavior.
	if err != nil {
		_, stopped := agent.AsStopError(err)
		execution.shouldIgnoreError = !stopped && !isToolAdmissionError(err)
		return execution, err
	}
	execution.shouldIgnoreError = true
	execution.resultProduced = true
	//  allow to return nil not provide function response.
	if r, ok := itool.ResolveDeclaration(tl).(function.LongRunner); ok && r.LongRunning() {
		if result == nil {
			return execution, nil
		}
	}
	// Permission and state-only results are framework protocol messages, not
	// normal tool output. Keep their default JSON representation.
	var formatter resultformat.Formatter
	if !isPermissionResult(result) && !suppressDefaultToolMessage {
		formatter = resultFormatterForTool(tl)
	}
	// Merged stream content and before-tool substitutions are likewise not
	// results the tool declared, so skipping keeps the output the call would
	// have had without a formatter instead of failing over a value the
	// formatter was never meant to receive.
	if formatter != nil {
		if reason, ok := undeclaredToolResult(ctx); ok {
			// A short-circuited call never ran the tool, so its formatter
			// not applying is expected. A configured formatter that a
			// completed stream never reaches is a contract mismatch worth
			// reporting.
			if reason == undeclaredReasonMergedStream {
				log.WarnfContext(
					ctx,
					"Skipping result formatter for %s: the stream ended "+
						"without a tool.FinalResultChunk, so the final "+
						"result is the merged stream content rather than "+
						"the tool's declared result",
					toolCall.Function.Name,
				)
			}
			formatter = nil
		}
	}
	// The state-delta input preserves the raw tool result's JSON independently
	// of model content conversion. Permission and state-only results are
	// filtered out downstream by the skip markers set during execution, so this
	// projection must not gate on them.
	needsStateDeltaInput := toolProvidesStateDelta(tl)
	defaultMsg, stateDeltaInput, err := buildDefaultToolMessage(
		ctx,
		toolCall.ID,
		result,
		formatter,
		needsStateDeltaInput,
	)
	if err != nil {
		log.WarnfContext(
			ctx,
			"Failed to build tool result message for %s: %v",
			toolCall.Function.Name,
			err,
		)
		// Rendering failed after the tool ran. No callback observed the result,
		// so the framework default stands as the state protocol content.
		execution.stateDeltaInput = stateDeltaInput
		return execution, err
	}
	defaultMsg.ToolName = toolCall.Function.Name
	if suppressDefaultToolMessage {
		ctx = markSyntheticStateOnlyToolChoice(ctx)
		execution.ctx = ctx
		choices, cbErr := p.buildToolResultChoices(
			ctx,
			toolCall,
			tl,
			result,
			modifiedArgs,
			index,
			defaultMsg,
		)
		if cbErr != nil {
			return execution, cbErr
		}
		execution.choices = choices
		execution.stateDeltaInput = stateDeltaInputAfterOverride(
			stateDeltaInput,
			defaultMsg,
			choices,
		)
		return execution, nil
	}

	choices, cbErr := p.buildToolResultChoices(
		ctx,
		toolCall,
		tl,
		result,
		modifiedArgs,
		index,
		defaultMsg,
	)
	if cbErr != nil {
		return execution, cbErr
	}

	log.DebugfContext(
		ctx,
		"CallableTool %s executed successfully, result: %s",
		toolCall.Function.Name,
		defaultMsg.Content,
	)

	execution.choices = choices
	execution.stateDeltaInput = stateDeltaInputAfterOverride(
		stateDeltaInput,
		defaultMsg,
		choices,
	)
	return execution, nil
}

func (p *FunctionCallResponseProcessor) buildToolResultChoices(
	ctx context.Context,
	toolCall model.ToolCall,
	tl tool.Tool,
	result any,
	modifiedArgs []byte,
	index int,
	defaultMsg model.Message,
) ([]model.Choice, error) {
	defaultChoices := []model.Choice{
		{Index: index, Message: defaultMsg},
	}
	if isPermissionResult(result) ||
		p.toolCallbacks == nil ||
		p.toolCallbacks.ToolResultMessages == nil {
		return defaultChoices, nil
	}
	customChoices, overridden, err := p.applyToolResultMessagesCallback(
		ctx,
		toolCall,
		tl,
		result,
		modifiedArgs,
		index,
		defaultMsg,
	)
	if err != nil {
		return nil, err
	}
	if overridden {
		return customChoices, nil
	}
	return defaultChoices, nil
}

func isPermissionResult(result any) bool {
	switch v := result.(type) {
	case tool.PermissionResult:
		return isPermissionResultStatus(v.Status)
	case *tool.PermissionResult:
		return v != nil && isPermissionResultStatus(v.Status)
	default:
		return false
	}
}

func isPermissionResultStatus(status string) bool {
	switch status {
	case tool.PermissionResultStatusDenied,
		tool.PermissionResultStatusApprovalRequired:
		return true
	default:
		return false
	}
}

// resolveToolCallTarget resolves the callable tool, applies compatibility remapping,
// and evaluates the optional tool execution filter.
func (p *FunctionCallResponseProcessor) resolveToolCallTarget(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	tools map[string]tool.Tool,
) (model.ToolCall, tool.Tool, bool, error) {
	tl, exists := tools[toolCall.Function.Name]
	if !exists {
		// Compatibility: map sub-agent name calls to transfer_to_agent if present.
		if mapped := findCompatibleTool(toolCall.Function.Name, tools, invocation); mapped != nil {
			tl = mapped
			if newArgs := convertToolArguments(
				invocation,
				toolCall.Function.Name, toolCall.Function.Arguments,
				mapped.Declaration().Name,
			); newArgs != nil {
				toolCall.Function.Name = mapped.Declaration().Name
				toolCall.Function.Arguments = newArgs
			}
		} else {
			toolNotFoundErr := toolNotFoundError(
				toolCall.Function.Name,
				tools,
				p.toolNameSuggestionOptions,
			)
			log.ErrorfContext(
				ctx,
				"CallableTool %s not found (agent=%s, model=%s)",
				toolCall.Function.Name,
				invocation.AgentName,
				invocation.Model.Info().Name,
			)
			return toolCall, nil, true, fmt.Errorf(
				"executeToolCall: %s",
				toolNotFoundErr,
			)
		}
	}
	if invocation != nil &&
		!invocation.RunOptions.ShouldExecuteTool(ctx, tl) {
		return toolCall, nil, true, nil
	}
	return toolCall, tl, false, nil
}

func defaultToolNameSuggestionOptions() toolNameSuggestionOptions {
	return toolNameSuggestionOptions{
		maxSuggestions: maxToolNameSuggestions,
		maxDistance:    maxToolNameDistance,
	}
}

func toolNotFoundError(
	name string,
	tools map[string]tool.Tool,
	options toolNameSuggestionOptions,
) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ErrorToolNotFound
	}
	suggestions := similarToolNames(name, tools, options)
	displayName := displayToolName(name)
	if len(suggestions) == 0 {
		return fmt.Sprintf("%s: %s", ErrorToolNotFound, displayName)
	}
	if len(suggestions) == 1 {
		return fmt.Sprintf(
			"%s: %s; did you mean %q?",
			ErrorToolNotFound,
			displayName,
			suggestions[0],
		)
	}
	return fmt.Sprintf(
		"%s: %s; did you mean one of %s?",
		ErrorToolNotFound,
		displayName,
		quotedToolNames(suggestions),
	)
}

func similarToolNames(
	name string,
	tools map[string]tool.Tool,
	options toolNameSuggestionOptions,
) []string {
	if options.maxSuggestions <= 0 || options.maxDistance < 0 {
		return nil
	}
	type candidate struct {
		name     string
		distance int
	}
	needle := strings.ToLower(strings.TrimSpace(name))
	candidates := make([]candidate, 0, len(tools))
	for toolName := range tools {
		trimmed := strings.TrimSpace(toolName)
		if trimmed == "" {
			continue
		}
		distance := toolNameEditDistance(
			needle,
			strings.ToLower(trimmed),
		)
		if distance <= options.maxDistance {
			candidates = append(candidates, candidate{
				name:     trimmed,
				distance: distance,
			})
			continue
		}
		if strings.Contains(needle, strings.ToLower(trimmed)) {
			candidates = append(candidates, candidate{
				name:     trimmed,
				distance: options.maxDistance + 1,
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].distance != candidates[j].distance {
			return candidates[i].distance < candidates[j].distance
		}
		return candidates[i].name < candidates[j].name
	})
	limit := len(candidates)
	if limit > options.maxSuggestions {
		limit = options.maxSuggestions
	}
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, candidates[i].name)
	}
	return out
}

func displayToolName(name string) string {
	name = collapseToolNameWhitespace(name)
	runes := []rune(name)
	if len(runes) <= maxToolNameErrorNameRunes {
		return name
	}
	return string(runes[:maxToolNameErrorNameRunes]) + "..."
}

func collapseToolNameWhitespace(name string) string {
	return strings.Join(strings.Fields(name), " ")
}

func quotedToolNames(names []string) string {
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		quoted = append(quoted, fmt.Sprintf("%q", name))
	}
	return strings.Join(quoted, ", ")
}

func toolNameEditDistance(a string, b string) int {
	if a == b {
		return 0
	}
	ar := []rune(a)
	br := []rune(b)
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	prev := make([]int, len(br)+1)
	curr := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i, ca := range ar {
		curr[0] = i + 1
		for j, cb := range br {
			cost := 1
			if ca == cb {
				cost = 0
			}
			curr[j+1] = min(
				curr[j]+1,
				prev[j+1]+1,
				prev[j]+cost,
			)
		}
		prev, curr = curr, prev
	}
	return prev[len(br)]
}

// applyToolResultMessagesCallback invokes the optional ToolResultMessages callback and
// converts its return value into choices. It returns:
//   - customChoices: the choices derived from callback output
//   - overridden: whether the default tool message should be replaced
//   - err: non-nil when the callback itself fails
func (p *FunctionCallResponseProcessor) applyToolResultMessagesCallback(
	ctx context.Context,
	toolCall model.ToolCall,
	tl tool.Tool,
	result any,
	modifiedArgs []byte,
	index int,
	defaultMsg model.Message,
) ([]model.Choice, bool, error) {
	raw, cbErr := p.toolCallbacks.RunToolResultMessages(
		ctx,
		&tool.ToolResultMessagesInput{
			ToolName:           toolCall.Function.Name,
			Declaration:        tl.Declaration(),
			Arguments:          modifiedArgs,
			Result:             result,
			ToolCallID:         toolCall.ID,
			DefaultToolMessage: defaultMsg,
		},
	)
	if cbErr != nil {
		log.Errorf("ToolResultMessages callback failed for %s: %v", toolCall.Function.Name, cbErr)
		return nil, false, fmt.Errorf("tool callback error: %w", cbErr)
	}

	var msgs []model.Message
	switch v := raw.(type) {
	case nil:
		// No override.
	case model.Message:
		msgs = []model.Message{v}
	case []model.Message:
		msgs = v
	default:
		log.Warnf("ToolResultMessages callback for %s returned unsupported type %T; expected model.Message or []model.Message", toolCall.Function.Name, v)
	}

	if len(msgs) == 0 {
		return nil, false, nil
	}

	customChoices := make([]model.Choice, 0, len(msgs))
	for _, msg := range msgs {
		msg = ensureToolResultMessageName(msg, toolCall)
		customChoices = append(customChoices, model.Choice{
			Index:   index,
			Message: msg,
		})
	}
	// When a callback is provided and returns non-empty messages,
	// the framework defers entirely to the callback for correctness.
	return customChoices, true, nil
}

func ensureToolResultMessageName(
	msg model.Message,
	toolCall model.ToolCall,
) model.Message {
	if msg.Role != model.RoleTool ||
		msg.ToolID != toolCall.ID ||
		msg.ToolName != "" {
		return msg
	}
	msg.ToolName = toolCall.Function.Name
	return msg
}

// createErrorChoice creates an error choice for tool execution failures.
func (p *FunctionCallResponseProcessor) createErrorChoice(index int, toolID string,
	errorMsg string) *model.Choice {
	return &model.Choice{
		Index: index,
		Message: model.Message{
			Role:    model.RoleTool,
			Content: errorMsg,
			ToolID:  toolID,
		},
	}
}

// collectParallelToolResults drains resultChan and preserves order by index.
// It returns only non-nil events. When ctx is cancelled mid-drain it returns
// the partial set together with ctx.Err() so callers can distinguish a
// completed-but-erroring run from a cancelled-mid-flight run.
func (p *FunctionCallResponseProcessor) collectParallelToolResults(
	ctx context.Context,
	resultChan <-chan toolResult,
	toolCallsCount int,
) ([]toolResult, error) {
	results := make([]toolResult, toolCallsCount)
	var err error
	for {
		select {
		case result, ok := <-resultChan:
			if !ok {
				// Channel closed, all results received.
				return p.compactToolResults(results), err
			}
			if result.index >= 0 && result.index < len(results) {
				results[result.index] = result
				if err == nil && result.err != nil {
					err = result.err
				}
			} else {
				log.ErrorfContext(
					ctx,
					"Tool result index %d out of range [0, %d)",
					result.index,
					len(results),
				)
			}
		case <-ctx.Done():
			// Context cancelled — siblings are aborting. Return what we
			// have plus ctx.Err so the caller knows results may be partial.
			log.WarnfContext(
				ctx,
				"Context cancelled while waiting for tool results: %v",
				ctx.Err(),
			)
			if err == nil {
				err = ctx.Err()
			}
			return p.compactToolResults(results), err
		}
	}
}

// mergeRemainingParallelToolResults drains any results left in a closed
// resultChan after wait() returns and merges them with already collected
// results in call-index order.
func (p *FunctionCallResponseProcessor) mergeRemainingParallelToolResults(
	ctx context.Context,
	collected []toolResult,
	resultChan <-chan toolResult,
	toolCallsCount int,
) ([]toolResult, error) {
	var results []toolResult
	var err error
	for result := range resultChan {
		if results == nil {
			results = make([]toolResult, toolCallsCount)
			for _, existing := range collected {
				if existing.index >= 0 && existing.index < len(results) {
					results[existing.index] = existing
				}
			}
		}
		if result.index >= 0 && result.index < len(results) {
			results[result.index] = result
			if err == nil && result.err != nil {
				err = result.err
			}
		} else {
			log.ErrorfContext(
				ctx,
				"Tool result index %d out of range [0, %d)",
				result.index,
				len(results),
			)
		}
	}
	if results == nil {
		return collected, nil
	}
	return p.compactToolResults(results), err
}

func runBeforeToolCallbackChain(
	ctx context.Context,
	callbacks *tool.Callbacks,
	args *tool.BeforeToolArgs,
) (context.Context, *tool.BeforeToolResult, error) {
	if callbacks == nil || len(callbacks.BeforeTool) == 0 {
		return ctx, nil, nil
	}
	trackedCtx, tracker := util.TrackCallbackContext(ctx)
	result, err := callbacks.RunBeforeTool(trackedCtx, args)
	if err != nil {
		if effCtx := tracker.Effective(); effCtx != nil {
			ctx = effCtx
		}
		return ctx, result, err
	}
	if result != nil && result.Context != nil {
		ctx = result.Context
	}
	return ctx, result, nil
}

func (p *FunctionCallResponseProcessor) runBeforeToolPluginCallbacks(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	toolDeclaration *tool.Declaration,
) (context.Context, model.ToolCall, any, error) {
	if invocation == nil || invocation.Plugins == nil {
		return ctx, toolCall, nil, nil
	}

	callbacks := invocation.Plugins.ToolCallbacks()
	if callbacks == nil {
		return ctx, toolCall, nil, nil
	}

	args := &tool.BeforeToolArgs{
		ToolCallID:  toolCall.ID,
		ToolName:    toolCall.Function.Name,
		Declaration: toolDeclaration,
		Arguments:   toolCall.Function.Arguments,
	}
	ctx, result, err := runBeforeToolCallbackChain(ctx, callbacks, args)
	if err != nil {
		log.ErrorfContext(
			ctx,
			"Before tool plugin failed for %s: %v",
			toolCall.Function.Name,
			err,
		)
		return ctx, toolCall, nil,
			fmt.Errorf("tool callback error: %w", err)
	}
	if result != nil && result.CustomResult != nil {
		if result.SkipStateDelta {
			ctx = withSkippedToolStateDelta(ctx)
		}
		return ctx, toolCall, result.CustomResult, nil
	}
	if result != nil && result.ModifiedArguments != nil {
		toolCall.Function.Arguments = result.ModifiedArguments
	}
	return ctx, toolCall, nil, nil
}

func (p *FunctionCallResponseProcessor) runBeforeToolCallbacks(
	ctx context.Context,
	toolCall model.ToolCall,
	toolDeclaration *tool.Declaration,
) (context.Context, model.ToolCall, any, error) {
	if p.toolCallbacks == nil {
		return ctx, toolCall, nil, nil
	}

	args := &tool.BeforeToolArgs{
		ToolCallID:  toolCall.ID,
		ToolName:    toolCall.Function.Name,
		Declaration: toolDeclaration,
		Arguments:   toolCall.Function.Arguments,
	}
	ctx, result, err := runBeforeToolCallbackChain(ctx, p.toolCallbacks, args)
	if err != nil {
		log.ErrorfContext(
			ctx,
			"Before tool callback failed for %s: %v",
			toolCall.Function.Name,
			err,
		)
		return ctx, toolCall, nil,
			fmt.Errorf("tool callback error: %w", err)
	}
	if result != nil && result.CustomResult != nil {
		if result.SkipStateDelta {
			ctx = withSkippedToolStateDelta(ctx)
		}
		return ctx, toolCall, result.CustomResult, nil
	}
	if result != nil && result.ModifiedArguments != nil {
		toolCall.Function.Arguments = result.ModifiedArguments
	}
	return ctx, toolCall, nil, nil
}

func (p *FunctionCallResponseProcessor) runAfterToolPluginCallbacks(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	toolDeclaration *tool.Declaration,
	toolResult any,
	toolErr error,
) (context.Context, any, bool, bool, error) {
	if invocation == nil || invocation.Plugins == nil {
		return ctx, toolResult, false, false, nil
	}

	callbacks := invocation.Plugins.ToolCallbacks()
	if callbacks == nil || len(callbacks.AfterTool) == 0 {
		return ctx, toolResult, false, false, nil
	}

	args := &tool.AfterToolArgs{
		ToolCallID:  toolCall.ID,
		ToolName:    toolCall.Function.Name,
		Declaration: toolDeclaration,
		Arguments:   toolCall.Function.Arguments,
		Result:      toolResult,
		Error:       toolErr,
		Meta:        extractMetaFromResult(toolResult),
	}
	afterResult, err := callbacks.RunAfterTool(ctx, args)
	if err != nil {
		log.ErrorfContext(
			ctx,
			"After tool plugin failed for %s: %v",
			toolCall.Function.Name,
			err,
		)
		return ctx, toolResult, false, false,
			fmt.Errorf("tool callback error: %w", err)
	}
	if afterResult != nil && afterResult.Context != nil {
		ctx = preserveUndeclaredToolResult(ctx, afterResult.Context)
	}
	skipSummarization := afterResult != nil &&
		afterResult.SkipSummarization
	// A non-nil CustomResult from a registered AfterTool hook is an explicit
	// plugin replacement and skips agent AfterTool callbacks. An empty
	// AfterTool list is skipped above so the released no-callback echo of
	// args.Result is not treated as an override.
	if afterResult != nil && afterResult.CustomResult != nil {
		if afterResult.SkipResultFormatter {
			ctx = withUndeclaredToolResult(
				ctx,
				undeclaredReasonAfterToolFormatterBypass,
			)
		}
		if afterResult.SkipStateDelta {
			ctx = withSkippedToolStateDelta(ctx)
		}
		return ctx, afterResult.CustomResult, true, skipSummarization, nil
	}
	return ctx, toolResult, false, skipSummarization, nil
}

func (p *FunctionCallResponseProcessor) runAfterToolCallbacks(
	ctx context.Context,
	toolCall model.ToolCall,
	toolDeclaration *tool.Declaration,
	toolResult any,
	toolErr error,
) (context.Context, any, bool, error) {
	if p.toolCallbacks == nil {
		return ctx, toolResult, false, nil
	}

	args := &tool.AfterToolArgs{
		ToolCallID:  toolCall.ID,
		ToolName:    toolCall.Function.Name,
		Declaration: toolDeclaration,
		Arguments:   toolCall.Function.Arguments,
		Result:      toolResult,
		Error:       toolErr,
		Meta:        extractMetaFromResult(toolResult),
	}
	afterResult, err := p.toolCallbacks.RunAfterTool(ctx, args)
	if err != nil {
		log.ErrorfContext(
			ctx,
			"After tool callback failed for %s: %v",
			toolCall.Function.Name,
			err,
		)
		return ctx, toolResult, false,
			fmt.Errorf("tool callback error: %w", err)
	}

	if afterResult != nil && afterResult.Context != nil {
		ctx = preserveUndeclaredToolResult(ctx, afterResult.Context)
	}
	skipSummarization := afterResult != nil &&
		afterResult.SkipSummarization
	if afterResult != nil && afterResult.CustomResult != nil {
		if afterResult.SkipResultFormatter {
			ctx = withUndeclaredToolResult(
				ctx,
				undeclaredReasonAfterToolFormatterBypass,
			)
		}
		if afterResult.SkipStateDelta {
			ctx = withSkippedToolStateDelta(ctx)
		}
		toolResult = afterResult.CustomResult
	}
	return ctx, toolResult, skipSummarization, nil
}

// extractMetaFromResult extracts metadata from tool result.
// For MCP mcpToolResult, returns the Meta field.
func extractMetaFromResult(result any) map[string]any {
	if result == nil {
		return nil
	}
	// Check for our wrapped mcpToolResult type (from tool/mcp package)
	type metaGetter interface {
		GetMeta() map[string]any
	}
	if mg, ok := result.(metaGetter); ok {
		return mg.GetMeta()
	}
	return nil
}

// executeToolWithCallbacks executes a tool with before/after callbacks.
// Returns (context, result, modifiedArguments, suppressDefaultToolMessage,
// skipSummarization, error).
func (p *FunctionCallResponseProcessor) executeToolWithCallbacks(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	tl tool.Tool,
	eventChan chan<- *event.Event,
) (context.Context, any, []byte, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, toolCall.Function.Arguments, false, false, admissionError(err)
	}
	// Inject tool call ID into context for callbacks to use.
	ctx = context.WithValue(ctx, tool.ContextKeyToolCallID{}, toolCall.ID)
	// Repair tool call arguments in place when needed.
	if !toolCallArgsOriginFromContext(ctx).native &&
		jsonrepair.IsToolCallArgumentsJSONRepairEnabled(invocation) {
		jsonrepair.RepairToolCallArgumentsInPlace(ctx, &toolCall)
	}
	rememberExecutingToolArgs(ctx, toolCall.Function.Arguments)
	toolDeclaration := tl.Declaration()
	ctx, toolCall, customResult, err := p.runBeforeToolPluginCallbacks(
		ctx,
		invocation,
		toolCall,
		toolDeclaration,
	)
	if err != nil {
		return ctx, nil, toolCall.Function.Arguments, false, false, admissionErrorForContext(ctx, err)
	}
	rememberExecutingToolArgs(ctx, toolCall.Function.Arguments)
	if customResult != nil {
		ctx = withStateDeltaSessionBaseline(ctx, invocation)
		ctx = withUndeclaredToolResult(
			ctx,
			undeclaredReasonBeforeToolShortCircuit,
		)
		return ctx, customResult, toolCall.Function.Arguments, false,
			false, nil
	}
	ctx, toolCall, customResult, err = p.runBeforeToolCallbacks(
		ctx,
		toolCall,
		toolDeclaration,
	)
	if err != nil {
		return ctx, nil, toolCall.Function.Arguments, false, false, admissionErrorForContext(ctx, err)
	}
	ctx = withStateDeltaSessionBaseline(ctx, invocation)
	rememberExecutingToolArgs(ctx, toolCall.Function.Arguments)
	if customResult != nil {
		ctx = withUndeclaredToolResult(
			ctx,
			undeclaredReasonBeforeToolShortCircuit,
		)
		return ctx, customResult, toolCall.Function.Arguments, false,
			false, nil
	}
	permissionResult, err := p.checkToolPermission(
		ctx,
		invocation,
		toolCall,
		tl,
		toolDeclaration,
	)
	if err != nil {
		return ctx, nil, toolCall.Function.Arguments, false, false, admissionErrorForContext(ctx, err)
	}
	if permissionResult != nil {
		ctx = withSkippedToolStateDelta(ctx)
		ctx = withSkippedToolSkipSummarization(ctx)
		return ctx, *permissionResult, toolCall.Function.Arguments, false,
			false, nil
	}
	// Callbacks may replace the context. Only the effective context controls
	// admission, and rejection before execution does not invoke after callbacks.
	ctx, toolResult, suppressDefaultToolMessage, started, toolErr := p.executeTool(
		ctx, invocation, toolCall, tl, eventChan,
	)
	if toolCallCanceledBeforeStart(started, toolErr) {
		return ctx, nil, toolCall.Function.Arguments, false, false, admissionError(toolErr)
	}
	if toolErr != nil {
		log.WarnfContext(
			ctx,
			"tool execute failed, function name: %v, arguments: %s, "+
				"result: %v, err: %v",
			toolCall.Function.Name,
			string(toolCall.Function.Arguments),
			toolResult,
			toolErr,
		)
	}
	ctx, toolResult, pluginOverride, skipSummarization, err :=
		p.runAfterToolPluginCallbacks(
			ctx,
			invocation,
			toolCall,
			toolDeclaration,
			toolResult,
			toolErr,
		)
	if err != nil {
		return ctx, toolResult, toolCall.Function.Arguments,
			suppressDefaultToolMessage, skipSummarization, err
	}
	if pluginOverride {
		if toolResult != nil {
			suppressDefaultToolMessage = false
		}
		pluginErr := toolErr
		if afterCallbackReplacedResult(toolErr, toolResult) {
			pluginErr = nil
		}
		return ctx, toolResult, toolCall.Function.Arguments,
			suppressDefaultToolMessage, skipSummarization, pluginErr
	}
	ctx, toolResult, localSkip, err := p.runAfterToolCallbacks(
		ctx,
		toolCall,
		toolDeclaration,
		toolResult,
		toolErr,
	)
	skipSummarization = skipSummarization || localSkip
	if err != nil {
		return ctx, toolResult, toolCall.Function.Arguments,
			suppressDefaultToolMessage, skipSummarization, err
	}
	if toolResult != nil {
		suppressDefaultToolMessage = false
	}
	// When the after-tool callback replaced the result with a CustomResult,
	// the original tool execution error should be cleared so that the
	// caller uses the replacement result as the tool response message
	// instead of discarding it due to a non-nil error.
	if afterCallbackReplacedResult(toolErr, toolResult) {
		toolErr = nil
	}
	return ctx, toolResult, toolCall.Function.Arguments,
		suppressDefaultToolMessage, skipSummarization, toolErr
}

func responseToolCallProviderData(response *model.Response) *model.ProviderData {
	if response == nil || len(response.Choices) == 0 {
		return nil
	}
	return response.Choices[0].Message.ProviderData
}

type nativeProviderDataToolCallArgsContextKey struct{}

type toolCallArgsOrigin struct {
	native   bool
	protocol string
}

func withNativeProviderDataToolCallArgs(ctx context.Context, data *model.ProviderData) context.Context {
	var origin toolCallArgsOrigin
	if data != nil {
		origin = toolCallArgsOrigin{native: true, protocol: data.Protocol}
	}
	if ctx == nil || toolCallArgsOriginFromContext(ctx) == origin {
		return ctx
	}
	// A legacy child clears the outer policy. Callbacks only need the origin,
	// not a reference to the potentially large native response payload.
	return context.WithValue(ctx, nativeProviderDataToolCallArgsContextKey{}, origin)
}

func toolCallArgsOriginFromContext(ctx context.Context) toolCallArgsOrigin {
	if ctx == nil {
		return toolCallArgsOrigin{}
	}
	origin, _ := ctx.Value(nativeProviderDataToolCallArgsContextKey{}).(toolCallArgsOrigin)
	return origin
}

func (p *FunctionCallResponseProcessor) checkToolPermission(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	tl tool.Tool,
	decl *tool.Declaration,
) (*tool.PermissionResult, error) {
	semanticTool := itool.ResolveSemantic(tl)
	req := &tool.PermissionRequest{
		Tool:        tl,
		ToolName:    toolCall.Function.Name,
		ToolCallID:  toolCall.ID,
		Declaration: decl,
		Arguments:   toolCall.Function.Arguments,
		Metadata:    tool.MetadataOf(semanticTool),
	}
	if checker, ok := semanticTool.(tool.PermissionChecker); ok {
		decision, err := checker.CheckPermission(ctx, req)
		result, err := normalizeToolPermissionResult(req, decision, err)
		if result != nil || err != nil {
			return result, err
		}
	}
	if invocation == nil || invocation.RunOptions.ToolPermissionPolicy == nil {
		return nil, nil
	}
	decision, err := invocation.RunOptions.ToolPermissionPolicy.CheckToolPermission(ctx, req)
	return normalizeToolPermissionResult(req, decision, err)
}

func normalizeToolPermissionResult(
	req *tool.PermissionRequest,
	decision tool.PermissionDecision,
	checkErr error,
) (*tool.PermissionResult, error) {
	if checkErr != nil {
		return nil, checkErr
	}
	decision, err := tool.NormalizePermissionDecision(decision)
	if err != nil {
		return nil, err
	}
	if decision.Action == tool.PermissionActionAllow {
		return nil, nil
	}
	result := tool.PermissionResultFor(req.ToolName, decision)
	return &result, nil
}

func rememberExecutingToolArgs(ctx context.Context, args []byte) {
	if ctx == nil {
		return
	}
	tracker, ok := ctx.Value(executingToolArgsContextKey{}).(*[]byte)
	if !ok || tracker == nil {
		return
	}
	*tracker = args
}

// afterCallbackReplacedResult returns true when the after-tool callback has
// replaced the original (failed) tool result with a non-nil custom result.
// In that case the original toolErr should be cleared so that the framework
// sends the replacement result as the tool response message to the model.
// StopError is excluded because it carries a control-flow signal that must
// not be silently swallowed by a callback result replacement.
func afterCallbackReplacedResult(toolErr error, toolResult any) bool {
	if toolErr == nil || toolResult == nil {
		return false
	}
	if _, ok := agent.AsStopError(toolErr); ok {
		return false
	}
	return true
}

// isStreamable returns true if the tool supports streaming and its stream
// preference is enabled.
func isStreamable(t tool.Tool) bool {
	_, ok := streamableTool(t)
	return ok
}

func streamableTool(t tool.Tool) (tool.StreamableTool, bool) {
	streamable, ok := t.(tool.StreamableTool)
	if !ok {
		return nil, false
	}
	probe := itool.ResolveSemantic(t)
	if _, ok := probe.(tool.StreamableTool); !ok {
		return nil, false
	}
	// Check if the tool has a stream preference and if it is enabled.
	if pref, ok := probe.(streamInnerPreference); ok && !pref.StreamInner() {
		return nil, false
	}
	return streamable, true
}

// executeTool executes the tool based on its capabilities. The last boolean
// reports whether a tool-call attempt started, independently of its error.
func (f *FunctionCallResponseProcessor) executeTool(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	tl tool.Tool,
	eventChan chan<- *event.Event,
) (context.Context, any, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, false, false, err
	}
	// Prefer streaming execution if the tool supports it.
	if streamable, ok := streamableTool(tl); ok {
		return f.executeStreamableTool(
			ctx, invocation, toolCall, streamable, eventChan,
		)
	}
	// Fallback to callable tool execution if supported.
	if callable, ok := tl.(tool.CallableTool); ok {
		ctx, result, started, err := f.executeCallableTool(ctx, toolCall, callable)
		return ctx, result, false, started, err
	}
	// StreamInner may cancel the context even when it declines streaming.
	if err := ctx.Err(); err != nil {
		return ctx, nil, false, false, err
	}
	return ctx, nil, false, false, fmt.Errorf("unsupported tool type: %T", tl)
}

// executeCallableTool executes a callable tool and reports whether any attempt started.
func (p *FunctionCallResponseProcessor) executeCallableTool(
	ctx context.Context,
	toolCall model.ToolCall,
	tl tool.CallableTool,
) (context.Context, any, bool, error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, false, err
	}
	callCtx := tool.WithoutToolResultAttachmentBudget(ctx)
	if p.toolRetryPolicy == nil {
		result, err := tl.Call(callCtx, toolCall.Function.Arguments)
		if err != nil {
			log.ErrorfContext(
				ctx,
				"CallableTool execution failed for %s: %v",
				toolCall.Function.Name,
				err,
			)
			return ctx, nil, true, fmt.Errorf("%s: %w", ErrorCallableToolExecution, err)
		}
		return ctx, result, true, nil
	}
	started := false
	runResult := toolretry.Execute(ctx, toolretry.ExecuteInput{
		ToolName:   toolCall.Function.Name,
		ToolCallID: toolCall.ID,
		Arguments:  toolCall.Function.Arguments,
		Policy:     p.toolRetryPolicy,
		Call: func(_ context.Context, args []byte) (any, error) {
			started = true
			return tl.Call(callCtx, args)
		},
		ResultError: func(result any) bool {
			return extractResultError(result)
		},
		IsTerminalError: func(err error) bool {
			_, ok := agent.AsStopError(err)
			return ok
		},
	})
	if runResult.Error != nil {
		log.ErrorfContext(
			ctx,
			"CallableTool execution failed for %s: %v",
			toolCall.Function.Name,
			runResult.Error,
		)
		return ctx, nil, started, fmt.Errorf("%s: %w", ErrorCallableToolExecution, runResult.Error)
	}
	return ctx, runResult.Result, started, nil
}

func extractResultError(result any) bool {
	if result == nil {
		return false
	}
	type resultErrorGetter interface {
		RetryResultError() bool
	}
	rg, ok := result.(resultErrorGetter)
	if !ok {
		return false
	}
	return rg.RetryResultError()
}

func buildDefaultToolMessage(
	ctx context.Context,
	toolCallID string,
	result any,
	formatter resultformat.Formatter,
	needsStateDeltaInput bool,
) (model.Message, []byte, error) {
	if formatter == nil {
		if msg, ok := itool.ResultMessage(result); ok {
			msg.ToolID = toolCallID
			if !needsStateDeltaInput {
				return msg, nil, nil
			}
			// Model content and the tool's state protocol are independent.
			// StateDelta providers continue to consume the raw result's JSON.
			stateDeltaInput, err := marshalStateDeltaInput(result)
			if err != nil {
				return model.Message{}, nil,
					fmt.Errorf("%s: %w", ErrorMarshalResult, err)
			}
			return msg, stateDeltaInput, nil
		}
		// Preserve legacy tool message serialization for default fallback content.
		// Use marshalJSONNoHTMLEscape so that <, >, & in tool output (e.g. Go source
		// code containing "<-done") are preserved verbatim instead of being escaped
		// to \u003c, \u003e, \u0026 which confuses LLMs reading the content.
		resultBytes, err := marshalJSONNoHTMLEscape(result)
		if err != nil {
			return model.Message{}, nil,
				fmt.Errorf("%s: %w", ErrorMarshalResult, err)
		}
		msg := model.Message{
			Role:    model.RoleTool,
			Content: string(resultBytes),
			ToolID:  toolCallID,
		}
		if !needsStateDeltaInput {
			return msg, nil, nil
		}
		return msg, resultBytes, nil
	}

	// Serialize the state payload before formatting. A formatter that mutates
	// the result in place must not leak presentation changes into persisted
	// state, and a formatting failure must still leave a completed tool's state
	// payload available to the caller.
	var stateDeltaInput []byte
	if needsStateDeltaInput {
		var err error
		stateDeltaInput, err = marshalStateDeltaInput(result)
		if err != nil {
			return model.Message{}, nil,
				fmt.Errorf("%s: %w", ErrorMarshalResult, err)
		}
	}
	content, err := formatToolResultWithRecover(ctx, formatter, result)
	if err != nil {
		return model.Message{}, stateDeltaInput,
			fmt.Errorf("%s: %w", ErrorFormatResult, err)
	}
	return model.Message{
		Role:    model.RoleTool,
		Content: content,
		ToolID:  toolCallID,
	}, stateDeltaInput, nil
}

// formatToolResultWithRecover converts formatter panics into flow errors so a
// completed tool is never re-run merely because presentation failed.
func formatToolResultWithRecover(
	ctx context.Context,
	formatter resultformat.Formatter,
	result any,
) (content string, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.ErrorfContext(
				ctx,
				log.PanicPrefix+" Tool result formatter panic: %v",
				r,
			)
			err = fmt.Errorf("tool result formatter panic: %v", r)
		}
	}()
	return formatter.Format(ctx, result)
}

// marshalJSONNoHTMLEscape serializes v to JSON without escaping <, >, & characters.
// Standard json.Marshal escapes these for HTML safety, but tool results are never
// embedded in HTML and the escaped sequences (\u003c, \u003e, \u0026) confuse LLMs
// that read the output as source code (e.g. Go channel operations "<-done").
func marshalJSONNoHTMLEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	// json.Encoder.Encode appends a trailing newline; trim it for Marshal parity.
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

type structuredStreamErrorOptIn interface {
	TRPCAgentGoStructuredStreamErrorsOptIn() bool
}

func streamableToolCallContext(
	ctx context.Context,
	tl tool.StreamableTool,
) context.Context {
	ctx = tool.WithFinalResultChunks(ctx)
	if !shouldRequestStructuredStreamErrors(tl) {
		return ctx
	}
	return tool.WithStructuredStreamErrors(ctx)
}

func shouldRequestStructuredStreamErrors(tl tool.StreamableTool) bool {
	if tl == nil {
		return false
	}
	pref, ok := itool.ResolveSemantic(tl).(structuredStreamErrorOptIn)
	return ok && pref.TRPCAgentGoStructuredStreamErrorsOptIn()
}

func innerTextModeForTool(tl tool.StreamableTool) tool.InnerTextMode {
	if tl == nil {
		return tool.InnerTextModeInclude
	}
	pref, ok := itool.ResolveSemantic(tl).(innerTextModePreference)
	if !ok {
		return tool.InnerTextModeInclude
	}
	return pref.InnerTextMode()
}

// executeStreamableTool executes a streamable tool. The last boolean reports
// whether StreamableCall started, including when stream consumption fails.
func (f *FunctionCallResponseProcessor) executeStreamableTool(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	tl tool.StreamableTool,
	eventChan chan<- *event.Event,
) (context.Context, any, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, false, false, err
	}
	callCtx := streamableToolCallContext(
		tool.WithoutToolResultAttachmentBudget(ctx),
		tl,
	)
	if err := callCtx.Err(); err != nil {
		return ctx, nil, false, false, err
	}
	reader, err := tl.StreamableCall(callCtx, toolCall.Function.Arguments)
	if err != nil {
		log.ErrorfContext(
			ctx,
			"StreamableTool execution failed for %s: %v",
			toolCall.Function.Name,
			err,
		)
		return ctx, nil, false, true, fmt.Errorf("%s: %w", ErrorStreamableToolExecution, err)
	}
	defer reader.Close()

	// Process stream chunks, handling:
	// Case 1: Raw sub-agent event passthrough.
	// Case 2: Plain text-like chunk. Emit partial tool.response event.
	contents, finalResult, err := f.consumeStream(
		ctx,
		invocation,
		toolCall,
		reader,
		eventChan,
		innerTextModeForTool(tl),
		shouldRequestStructuredStreamErrors(tl),
	)
	if err != nil {
		return ctx, nil, false, true, err
	}
	if finalResult.seen {
		return ctx, finalResult.value, finalResult.value == nil, true, nil
	}
	// If we forwarded inner events, still return the merged content as the tool
	// result so it can be recorded in the tool response message for the next LLM
	// turn (to satisfy providers that require tool messages). The UI example
	// suppresses printing these aggregated strings to avoid duplication; they are
	// primarily for model consumption.
	return withUndeclaredToolResult(ctx, undeclaredReasonMergedStream),
		tool.Merge(contents), false, true, nil
}

type streamFinalResult struct {
	seen  bool
	value any
}

type streamInnerEventState struct {
	pendingGraphToolErrorEvent *event.Event
}

type normalizedFinalResultChunk struct {
	result     any
	stateDelta map[string][]byte
}

type syntheticStateOnlyToolChoiceKey struct{}

func markSyntheticStateOnlyToolChoice(ctx context.Context) context.Context {
	return context.WithValue(ctx, syntheticStateOnlyToolChoiceKey{}, true)
}

func hasSyntheticStateOnlyToolChoice(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	synthetic, _ := ctx.Value(syntheticStateOnlyToolChoiceKey{}).(bool)
	return synthetic
}

type undeclaredToolResultKey struct{}

// undeclaredToolResultReason explains why a final tool result is not a value
// the tool declared, so a formatter typed on the tool's output must not
// receive it.
type undeclaredToolResultReason int

const (
	// undeclaredReasonMergedStream marks stream content the framework merged
	// because a streamable tool ended its stream without a
	// tool.FinalResultChunk. Its type is whatever tool.Merge produced from
	// the emitted chunks, not the tool's declared output type.
	undeclaredReasonMergedStream undeclaredToolResultReason = iota + 1
	// undeclaredReasonBeforeToolShortCircuit marks a result a before-tool
	// callback or plugin substituted for the call. The tool never ran, so
	// the value is whatever the callback layer chose to report.
	undeclaredReasonBeforeToolShortCircuit
	// undeclaredReasonAfterToolFormatterBypass marks a result an after-tool
	// callback or plugin explicitly requested to serialize without the tool's
	// configured result formatter.
	undeclaredReasonAfterToolFormatterBypass
)

// withUndeclaredToolResult records why the final result of the tool call in
// flight is not a value the tool declared. The record is set once and never
// cleared: a later callback replacing the result does not turn it into a
// declared one, because nothing constrains what a callback may substitute.
func withUndeclaredToolResult(
	ctx context.Context,
	reason undeclaredToolResultReason,
) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, undeclaredToolResultKey{}, reason)
}

// undeclaredToolResult reports why the final result of the tool call in flight
// is not a value the tool declared, if it is not.
func undeclaredToolResult(
	ctx context.Context,
) (undeclaredToolResultReason, bool) {
	if ctx == nil {
		return 0, false
	}
	reason, ok := ctx.Value(
		undeclaredToolResultKey{},
	).(undeclaredToolResultReason)
	return reason, ok
}

// preserveUndeclaredToolResult carries the record onto a context a callback
// replaced wholesale. Provenance cannot depend on callbacks propagating
// framework context values: losing it would hand a formatter a value the tool
// never declared.
func preserveUndeclaredToolResult(
	prev context.Context,
	next context.Context,
) context.Context {
	reason, ok := undeclaredToolResult(prev)
	if !ok {
		return next
	}
	return withUndeclaredToolResult(next, reason)
}

// consumeStream reads all chunks from the reader and processes them.
func (f *FunctionCallResponseProcessor) consumeStream(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	reader *tool.StreamReader,
	eventChan chan<- *event.Event,
	innerTextMode tool.InnerTextMode,
	structuredErrors bool,
) ([]any, streamFinalResult, error) {
	var contents []any
	var finalResult streamFinalResult
	var innerEventState streamInnerEventState
	for {
		chunk, err := reader.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.ErrorfContext(
				ctx,
				"StreamableTool execution failed for %s: receive chunk "+
					"from stream reader failed: %v, may merge "+
					"incomplete data",
				toolCall.Function.Name,
				err,
			)
			break
		}

		if err := f.processStreamChunk(
			ctx,
			invocation,
			toolCall,
			chunk,
			eventChan,
			&contents,
			&finalResult,
			&innerEventState,
			innerTextMode,
			structuredErrors,
		); err != nil {
			return contents, finalResult, err
		}
	}
	if structuredErrors && innerEventState.pendingGraphToolErrorEvent != nil {
		return contents, finalResult, streamToolEventError(
			innerEventState.pendingGraphToolErrorEvent,
		)
	}
	return contents, finalResult, nil
}

// appendInnerEventContent extracts textual content from an inner event and appends it.
func (f *FunctionCallResponseProcessor) appendInnerEventContent(
	ev *event.Event,
	contents *[]any,
) {
	if ev.Response != nil && len(ev.Response.Choices) > 0 {
		ch := ev.Response.Choices[0]
		if ch.Delta.Content != "" {
			*contents = append(*contents, ch.Delta.Content)
		} else if ch.Message.Role == model.RoleAssistant &&
			ch.Message.Content != "" {
			*contents = append(*contents, ch.Message.Content)
		}
	}
}

// buildPartialToolResponseEvent constructs a partial tool.response event.
func (f *FunctionCallResponseProcessor) buildPartialToolResponseEvent(
	inv *agent.Invocation,
	toolCall model.ToolCall,
	text string,
) *event.Event {
	resp := &model.Response{
		ID:      uuid.New().String(),
		Object:  model.ObjectTypeToolResponse,
		Created: time.Now().Unix(),
		Model:   inv.Model.Info().Name,
		Choices: []model.Choice{{
			Index:   0,
			Message: model.Message{Role: model.RoleTool, ToolID: toolCall.ID},
			Delta:   model.Message{Role: model.RoleTool, Content: text, ToolID: toolCall.ID},
		}},
		Timestamp: time.Now(),
		Done:      false,
		IsPartial: true,
	}
	return event.New(
		inv.InvocationID,
		inv.AgentName,
		event.WithResponse(resp),
	)
}

func (f *FunctionCallResponseProcessor) buildStateDeltaToolResponseEvent(
	inv *agent.Invocation,
	toolCall model.ToolCall,
	stateDelta map[string][]byte,
) *event.Event {
	evt := f.buildPartialToolResponseEvent(inv, toolCall, "")
	if evt != nil && len(stateDelta) > 0 {
		evt.StateDelta = cloneEventStateDelta(stateDelta)
	}
	return evt
}

func cloneEventStateDelta(stateDelta map[string][]byte) map[string][]byte {
	if len(stateDelta) == 0 {
		return nil
	}
	cloned := make(map[string][]byte, len(stateDelta))
	for key, value := range stateDelta {
		if value == nil {
			cloned[key] = nil
			continue
		}
		cloned[key] = append([]byte(nil), value...)
	}
	return cloned
}

func streamToolEventError(ev *event.Event) error {
	if ev == nil || !ev.IsError() {
		return nil
	}
	if ev.Error != nil && ev.Error.Type == agent.ErrorTypeStopAgentError {
		return agent.NewStopError(ev.Error.Message)
	}
	if isRetryingGraphNodeErrorEvent(ev) {
		return nil
	}
	if ev.Error != nil {
		return fmt.Errorf(
			"%s: %s: %s",
			ErrorStreamableToolExecution,
			ev.Error.Type,
			ev.Error.Message,
		)
	}
	return fmt.Errorf(ErrorStreamableToolExecution)
}

func isGraphToolExecutionErrorEvent(ev *event.Event) bool {
	if ev == nil || ev.Response == nil || ev.StateDelta == nil {
		return false
	}
	if ev.Response.Object != model.ObjectTypeToolResponse {
		return false
	}
	_, ok := ev.StateDelta[graph.MetadataKeyTool]
	return ok
}

func isRetryingGraphNodeErrorEvent(ev *event.Event) bool {
	if ev == nil ||
		ev.Error == nil ||
		ev.StateDelta == nil {
		return false
	}
	rawMetadata := ev.StateDelta[graph.MetadataKeyNode]
	if len(rawMetadata) == 0 {
		return false
	}
	var metadata graph.NodeExecutionMetadata
	if err := json.Unmarshal(rawMetadata, &metadata); err != nil {
		return false
	}
	return metadata.Phase == graph.ExecutionPhaseError && metadata.Retrying
}

// marshalChunkToText converts a chunk content into a string representation.
func marshalChunkToText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	default:
		if bts, e := marshalJSONNoHTMLEscape(v); e == nil {
			return string(bts)
		}
		return fmt.Sprintf("%v", v)
	}
}

// compactToolResults keeps received tool results while preserving order.
// Results without an event may still carry executed args for merged metadata.
func (p *FunctionCallResponseProcessor) compactToolResults(
	results []toolResult,
) []toolResult {
	filtered := make([]toolResult, 0, len(results))
	for _, result := range results {
		if result.event != nil || result.toolArgs != nil ||
			result.err != nil || result.stateDelta != nil {
			filtered = append(filtered, result)
		}
	}
	return filtered
}

func newToolCallResponseEvent(
	invocation *agent.Invocation,
	functionCallResponse *model.Response,
	functionResponses []model.Choice) *event.Event {
	// Create function response event.
	e := event.NewResponseEvent(
		invocation.InvocationID,
		invocation.AgentName,
		&model.Response{
			Object:    model.ObjectTypeToolResponse,
			Created:   time.Now().Unix(),
			Model:     functionCallResponse.Model,
			Choices:   functionResponses,
			Timestamp: time.Now(),
		},
	)
	agent.InjectIntoEvent(invocation, e)
	return e
}

func newMinimalToolCallResponseEvent(
	invocation *agent.Invocation,
	functionCallResponse *model.Response,
	toolCall model.ToolCall,
	index int,
	toolArgs []byte,
) *event.Event {
	ev := newToolCallResponseEvent(
		invocation,
		functionCallResponse,
		[]model.Choice{newMinimalToolChoice(toolCall, index)},
	)
	annotateToolCallArgs(ev, toolCall, toolArgs)
	return ev
}

func newMinimalToolChoice(
	toolCall model.ToolCall,
	index int,
) model.Choice {
	return model.Choice{
		Index: index,
		Message: model.Message{
			Role:     model.RoleTool,
			ToolID:   toolCall.ID,
			ToolName: toolCall.Function.Name,
		},
	}
}

func mergeParallelToolCallResponseEvents(es []*event.Event) *event.Event {
	switch len(es) {
	case 0:
		return nil
	case 1:
		return es[0]
	default:
	}

	mergedChoices := collectMergedChoices(es)
	mergedDelta := collectStateDelta(es)
	mergedToolArgs := collectToolCallArgs(es)
	baseEvent := findBaseEvent(es)
	resp := buildMergedToolResponse(baseEvent, mergedChoices)
	mergedEvent := buildMergedEvent(baseEvent, resp)

	if len(mergedDelta) > 0 {
		mergedEvent.StateDelta = mergedDelta
	}
	if len(mergedToolArgs) > 0 {
		if err := event.SetExtension(
			mergedEvent,
			event.ToolCallArgsExtensionKey,
			mergedToolArgs,
		); err != nil {
			log.Warnf("Failed to merge tool call args extension: %v", err)
		}
	}
	if shouldSkipSummarization(es) {
		markSkipSummarization(mergedEvent)
	}
	return mergedEvent
}

// collectMergedChoices collects the choices from all events.
func collectMergedChoices(es []*event.Event) []model.Choice {
	totalChoices := 0
	for _, e := range es {
		if e != nil && e.Response != nil {
			totalChoices += len(e.Response.Choices)
		}
	}

	mergedChoices := make([]model.Choice, 0, totalChoices)
	for _, e := range es {
		// Add nil checks to prevent panic
		if e != nil && e.Response != nil {
			mergedChoices = append(mergedChoices, e.Response.Choices...)
		}
	}
	return mergedChoices
}

// collectStateDelta collects the state delta from all events.
func collectStateDelta(es []*event.Event) map[string][]byte {
	mergedDelta := map[string][]byte{}
	for _, e := range es {
		if e == nil || len(e.StateDelta) == 0 {
			continue
		}
		for k, v := range e.StateDelta {
			mergedDelta[k] = v
		}
	}
	return mergedDelta
}

func collectToolCallArgs(es []*event.Event) map[string]string {
	var merged map[string]string
	for _, e := range es {
		args, ok, err := event.GetExtension[map[string]string](
			e,
			event.ToolCallArgsExtensionKey,
		)
		if err != nil {
			log.Warnf("Failed to decode tool call args extension: %v", err)
			continue
		}
		if !ok || len(args) == 0 {
			continue
		}
		if merged == nil {
			merged = make(map[string]string)
		}
		for toolCallID, toolArgs := range args {
			merged[toolCallID] = toolArgs
		}
	}
	return merged
}

// findBaseEvent finds a valid base event for metadata.
func findBaseEvent(es []*event.Event) *event.Event {
	for _, e := range es {
		if e != nil {
			return e
		}
	}
	return nil
}

// buildMergedToolResponse builds the merged tool response.
func buildMergedToolResponse(baseEvent *event.Event, mergedChoices []model.Choice) *model.Response {
	modelName := "unknown"
	if baseEvent != nil && baseEvent.Response != nil {
		modelName = baseEvent.Response.Model
	}
	return &model.Response{
		ID:        uuid.New().String(),
		Object:    model.ObjectTypeToolResponse,
		Created:   time.Now().Unix(),
		Model:     modelName,
		Choices:   mergedChoices,
		Timestamp: time.Now(),
	}
}

// buildMergedEvent builds the merged event.
func buildMergedEvent(baseEvent *event.Event, resp *model.Response) *event.Event {
	// If we have a base event, carry over invocation, author and branch.
	if baseEvent != nil {
		return event.New(baseEvent.InvocationID, baseEvent.Author, event.WithResponse(resp))
	}
	// Fallback: construct without base metadata.
	return event.New("", "", event.WithResponse(resp))
}

// shouldSkipSummarization checks if any event prefers skipping summarization.
func shouldSkipSummarization(es []*event.Event) bool {
	for _, e := range es {
		if e != nil && e.Actions != nil && e.Actions.SkipSummarization {
			return true
		}
	}
	return false
}

func markSkipSummarization(ev *event.Event) {
	if ev == nil {
		return
	}
	if ev.Actions == nil {
		ev.Actions = &event.EventActions{}
	}
	ev.Actions.SkipSummarization = true
}

func clearSkipSummarization(ev *event.Event) {
	if ev == nil || ev.Actions == nil {
		return
	}
	ev.Actions.SkipSummarization = false
	if *ev.Actions == (event.EventActions{}) {
		ev.Actions = nil
	}
}

func toolPrefersSkipSummarization(tl tool.Tool) bool {
	if skipper, ok := itool.ResolveSemantic(tl).(summarizationSkipper); ok {
		return skipper.SkipSummarization()
	}
	return false
}

// findCompatibleTool attempts to map a requested (missing) tool name to a compatible tool.
// For models that directly call sub-agent names, map to transfer_to_agent when available.
func findCompatibleTool(requested string, tools map[string]tool.Tool, invocation *agent.Invocation) tool.Tool {
	transfer, ok := tools[transfer.TransferToolName]
	if !ok || invocation == nil || invocation.Agent == nil {
		return nil
	}
	for _, a := range invocation.Agent.SubAgents() {
		if a.Info().Name == requested {
			return transfer
		}
	}
	return nil
}

// convertToolArguments converts original args to the mapped tool args when needed.
// When mapping sub-agent name -> transfer_to_agent, wrap message and set agent_name.
func convertToolArguments(
	invocation *agent.Invocation,
	originalName string,
	originalArgs []byte,
	targetName string,
) []byte {
	if targetName != transfer.TransferToolName {
		return nil
	}

	var input subAgentCall
	if len(originalArgs) > 0 {
		var err error
		if jsonrepair.IsToolCallArgumentsJSONRepairEnabled(invocation) {
			err = jsonutils.DecodeLeadingJSON(string(originalArgs), &input)
		} else {
			err = json.Unmarshal(originalArgs, &input)
		}
		if err != nil {
			log.Warnf("Failed to unmarshal sub-agent call arguments for %s: %v", originalName, err)
			return nil
		}
	}

	message := input.Message
	if message == "" {
		message = defaultTransferMessage
	}

	req := &transfer.Request{
		AgentName: originalName,
		Message:   message,
	}

	b, err := json.Marshal(req)
	if err != nil {
		log.Warnf("Failed to marshal transfer request for %s: %v", originalName, err)
		return nil
	}
	return b
}

// processStreamChunk handles a single streamed chunk and updates contents and events.
func (f *FunctionCallResponseProcessor) processStreamChunk(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	chunk tool.StreamChunk,
	eventChan chan<- *event.Event,
	contents *[]any,
	finalResult *streamFinalResult,
	innerEventState *streamInnerEventState,
	innerTextMode tool.InnerTextMode,
	structuredErrors bool,
) error {
	if finalChunk, ok := normalizeFinalResultChunk(chunk.Content); ok {
		return f.handleFinalResultChunk(
			ctx,
			invocation,
			toolCall,
			eventChan,
			finalResult,
			innerEventState,
			finalChunk,
			structuredErrors,
		)
	}
	if ev, ok := chunk.Content.(*event.Event); ok {
		return f.handleStreamInnerEvent(
			ctx,
			eventChan,
			contents,
			innerEventState,
			ev,
			innerTextMode,
			structuredErrors,
		)
	}
	return f.handlePlainStreamChunk(
		ctx,
		invocation,
		toolCall,
		eventChan,
		contents,
		innerEventState,
		chunk.Content,
		structuredErrors,
	)
}

func normalizeFinalResultChunk(content any) (*normalizedFinalResultChunk, bool) {
	switch v := content.(type) {
	case tool.FinalResultChunk:
		if v.Result == nil {
			return nil, true
		}
		return &normalizedFinalResultChunk{result: v.Result}, true
	case *tool.FinalResultChunk:
		if v == nil || v.Result == nil {
			return nil, true
		}
		return &normalizedFinalResultChunk{result: v.Result}, true
	case tool.FinalResultStateChunk:
		if v.Result == nil && len(v.StateDelta) == 0 {
			return nil, true
		}
		return &normalizedFinalResultChunk{
			result:     v.Result,
			stateDelta: cloneEventStateDelta(v.StateDelta),
		}, true
	case *tool.FinalResultStateChunk:
		if v == nil || (v.Result == nil && len(v.StateDelta) == 0) {
			return nil, true
		}
		return &normalizedFinalResultChunk{
			result:     v.Result,
			stateDelta: cloneEventStateDelta(v.StateDelta),
		}, true
	default:
		return nil, false
	}
}

func (f *FunctionCallResponseProcessor) handleFinalResultChunk(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	eventChan chan<- *event.Event,
	finalResult *streamFinalResult,
	innerEventState *streamInnerEventState,
	finalChunk *normalizedFinalResultChunk,
	structuredErrors bool,
) error {
	if err := flushPendingGraphToolError(innerEventState, nil, structuredErrors); err != nil {
		return err
	}
	if finalChunk != nil && finalResult != nil {
		finalResult.seen = true
		finalResult.value = finalChunk.result
	}
	if finalChunk == nil || len(finalChunk.stateDelta) == 0 || eventChan == nil {
		return nil
	}
	deltaEvent := f.buildStateDeltaToolResponseEvent(invocation, toolCall, finalChunk.stateDelta)
	return agent.EmitEvent(ctx, invocation, eventChan, deltaEvent)
}

func (f *FunctionCallResponseProcessor) handleStreamInnerEvent(
	ctx context.Context,
	eventChan chan<- *event.Event,
	contents *[]any,
	innerEventState *streamInnerEventState,
	ev *event.Event,
	innerTextMode tool.InnerTextMode,
	structuredErrors bool,
) error {
	if err := flushPendingGraphToolError(innerEventState, ev, structuredErrors); err != nil {
		return err
	}
	filteredEvent, shouldEmit := filterForwardedInnerTextEvent(
		ev,
		innerTextMode,
	)
	if shouldEmit {
		if err := event.EmitEvent(ctx, eventChan, filteredEvent); err != nil {
			return err
		}
	}
	f.appendInnerEventContent(ev, contents)
	if !structuredErrors {
		return nil
	}
	if isGraphToolExecutionErrorEvent(ev) {
		if innerEventState != nil {
			innerEventState.pendingGraphToolErrorEvent = ev
		}
		return nil
	}
	return streamToolEventError(ev)
}

func filterForwardedInnerTextEvent(
	ev *event.Event,
	mode tool.InnerTextMode,
) (*event.Event, bool) {
	if ev == nil || mode != tool.InnerTextModeExclude {
		return ev, ev != nil
	}
	if ev.Response == nil || len(ev.Response.Choices) == 0 {
		return ev, true
	}

	filtered := *ev
	filtered.Response = ev.Response.Clone()
	modified := false
	for i := range filtered.Response.Choices {
		choice := &filtered.Response.Choices[i]
		if filtered.Response.Object == model.ObjectTypeChatCompletionChunk &&
			clearForwardedMessageText(&choice.Delta) {
			modified = true
		}
		if choice.Message.Role == model.RoleAssistant &&
			clearForwardedMessageText(&choice.Message) {
			modified = true
		}
	}
	if !modified {
		return ev, true
	}
	return &filtered, shouldEmitFilteredInnerEvent(&filtered)
}

func shouldEmitFilteredInnerEvent(ev *event.Event) bool {
	if ev == nil {
		return false
	}
	if responseHasForwardablePayload(ev.Response) {
		return true
	}
	if len(ev.StateDelta) > 0 || ev.Error != nil ||
		ev.StructuredOutput != nil || ev.ExecutionTrace != nil ||
		ev.Actions != nil || ev.RequiresCompletion {
		return true
	}
	return ev.Object != "" &&
		ev.Object != model.ObjectTypeChatCompletion &&
		ev.Object != model.ObjectTypeChatCompletionChunk
}

func clearForwardedMessageText(msg *model.Message) bool {
	if msg == nil {
		return false
	}
	modified := false
	if msg.Content != "" {
		msg.Content = ""
		modified = true
	}
	filteredParts, removed := removeForwardedTextContentParts(
		msg.ContentParts,
	)
	if removed {
		msg.ContentParts = filteredParts
		modified = true
	}
	return modified
}

func removeForwardedTextContentParts(
	parts []model.ContentPart,
) ([]model.ContentPart, bool) {
	if len(parts) == 0 {
		return parts, false
	}
	kept := make([]model.ContentPart, 0, len(parts))
	removed := false
	for _, part := range parts {
		if part.Type == model.ContentTypeText {
			removed = true
			continue
		}
		kept = append(kept, part)
	}
	if !removed {
		return parts, false
	}
	return kept, true
}

func responseHasForwardablePayload(rsp *model.Response) bool {
	if rsp == nil {
		return false
	}
	if rsp.Error != nil {
		return true
	}
	for i := range rsp.Choices {
		choice := rsp.Choices[i]
		if choice.Delta.Content != "" || choice.Delta.ToolID != "" ||
			len(choice.Delta.ContentParts) > 0 ||
			len(choice.Delta.ToolCalls) > 0 ||
			choice.Delta.ReasoningContent != "" {
			return true
		}
		if choice.Message.Content != "" || choice.Message.ToolID != "" ||
			len(choice.Message.ContentParts) > 0 ||
			len(choice.Message.ToolCalls) > 0 ||
			choice.Message.ReasoningContent != "" {
			return true
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			return true
		}
	}
	return false
}

func (f *FunctionCallResponseProcessor) handlePlainStreamChunk(
	ctx context.Context,
	invocation *agent.Invocation,
	toolCall model.ToolCall,
	eventChan chan<- *event.Event,
	contents *[]any,
	innerEventState *streamInnerEventState,
	content any,
	structuredErrors bool,
) error {
	if err := flushPendingGraphToolError(innerEventState, nil, structuredErrors); err != nil {
		return err
	}
	text := marshalChunkToText(content)
	if text == "" {
		return nil
	}
	*contents = append(*contents, text)
	if eventChan == nil {
		return nil
	}
	partial := f.buildPartialToolResponseEvent(invocation, toolCall, text)
	return agent.EmitEvent(ctx, invocation, eventChan, partial)
}

func flushPendingGraphToolError(
	state *streamInnerEventState,
	nextEvent *event.Event,
	structuredErrors bool,
) error {
	if !structuredErrors {
		return nil
	}
	if state == nil || state.pendingGraphToolErrorEvent == nil {
		return nil
	}
	if nextEvent != nil {
		if isRetryingGraphNodeErrorEvent(nextEvent) {
			state.pendingGraphToolErrorEvent = nil
			return nil
		}
		if nextEvent.IsError() {
			state.pendingGraphToolErrorEvent = nil
			return nil
		}
	}
	err := streamToolEventError(state.pendingGraphToolErrorEvent)
	state.pendingGraphToolErrorEvent = nil
	return err
}

func acquireToolCapacity(ctx context.Context, name string) (func(), error) {
	release := func() {}
	if limiter := toolcall.LimiterFromContext(ctx); limiter != nil {
		var err error
		release, err = limiter.Acquire(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("wait for tool concurrency: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// toolCallCanceledBeforeStart distinguishes admission rejection from a tool
// returning the same cancellation error after an attempt has already run.
func toolCallCanceledBeforeStart(started bool, err error) bool {
	return !started && (errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded))
}
