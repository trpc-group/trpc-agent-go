//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package agent provides the core agent functionality.
package agent

import (
	"context"
	"fmt"
	"runtime/debug"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/afteragent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// ErrorTypeAgentCallbackError is used for errors from agent callbacks (before/after hooks).
const ErrorTypeAgentCallbackError = "agent_callback_error"

const (
	callbackPanicErrFmt = "%s: %v"
	callbackPanicLogFmt = log.PanicPrefix + " %s (invocation: %s, agent: %s): " +
		"%v\n%s"

	beforeAgentCallbackPanic = "before agent callback panic"
	afterAgentCallbackPanic  = "after agent callback panic"
)

// BeforeAgentCallback is called before the agent runs.
// Returns (customResponse, error).
// - customResponse: if not nil, this response will be returned to user and agent execution will be skipped.
// - error: if not nil, agent execution will be stopped with this error.
// Deprecated: Use BeforeAgentCallbackStructured instead for better type safety and context passing.
type BeforeAgentCallback = func(ctx context.Context, invocation *Invocation) (*model.Response, error)

// AfterAgentCallback is called after the agent runs.
// Returns (customResponse, error).
// - customResponse: if not nil, this response will be used instead of the actual agent response.
// - error: if not nil, this error will be returned.
// Deprecated: Use AfterAgentCallbackStructured instead for better type safety and context passing.
type AfterAgentCallback = func(ctx context.Context, invocation *Invocation, runErr error) (*model.Response, error)

// BeforeAgentArgs contains all parameters for before agent callback.
type BeforeAgentArgs struct {
	// Invocation is the invocation context.
	Invocation *Invocation
}

// BeforeAgentResult contains the return value for before agent callback.
type BeforeAgentResult struct {
	// Context if not nil, will be used by the framework for subsequent operations.
	Context context.Context
	// CustomResponse if not nil, will skip agent execution and return this response.
	CustomResponse *model.Response
}

// BeforeAgentCallbackStructured is called before the agent runs.
// Returns (result, error).
// - result: contains optional custom response and context for subsequent operations.
//   - CustomResponse: if not nil, this response will be returned to user and agent execution will be skipped.
//   - Context: if not nil, will be used by the framework for subsequent operations.
//
// - error: if not nil, agent execution will be stopped with this error.
type BeforeAgentCallbackStructured = func(
	ctx context.Context,
	args *BeforeAgentArgs,
) (*BeforeAgentResult, error)

// AfterAgentArgs contains all parameters for after agent callback.
type AfterAgentArgs struct {
	// Invocation is the invocation context.
	Invocation *Invocation
	// FullResponseEvent is the final response event from agent execution (may be nil).
	FullResponseEvent *event.Event
	// Error is the error occurred during agent execution (may be nil).
	Error error
}

// AfterAgentResult contains the return value for after agent callback.
type AfterAgentResult struct {
	// Context if not nil, will be used by the framework for subsequent operations.
	Context context.Context
	// CustomResponse if not nil, will replace the original response.
	CustomResponse *model.Response
}

// AfterAgentCallbackStructured is called after the agent runs.
// Returns (result, error).
// - result: contains optional custom response and context for subsequent operations.
//   - CustomResponse: if not nil, this response will be used instead of the actual agent response.
//   - Context: if not nil, will be used by the framework for subsequent operations.
//
// - error: if not nil, this error will be returned.
type AfterAgentCallbackStructured = func(
	ctx context.Context,
	args *AfterAgentArgs,
) (*AfterAgentResult, error)

// Callbacks holds callbacks for agent operations.
// Internally stores the new structured callback types.
type Callbacks struct {
	// BeforeAgent is a list of callbacks called before the agent runs.
	BeforeAgent []BeforeAgentCallbackStructured
	// AfterAgent is a list of callbacks called after the agent runs.
	AfterAgent []AfterAgentCallbackStructured
	// continueOnError controls whether to continue executing callbacks when an error occurs.
	// Default: false (stop on first error)
	continueOnError bool
	// continueOnResponse controls whether to continue executing callbacks when a CustomResponse is returned.
	// Default: false (stop on first CustomResponse)
	continueOnResponse bool
}

// CallbacksOption configures Callbacks behavior.
type CallbacksOption func(*Callbacks)

// WithContinueOnError sets whether to continue executing callbacks when an error occurs.
func WithContinueOnError(continueOnError bool) CallbacksOption {
	return func(c *Callbacks) {
		c.continueOnError = continueOnError
	}
}

// WithContinueOnResponse sets whether to continue executing callbacks when a CustomResponse is returned.
func WithContinueOnResponse(continueOnResponse bool) CallbacksOption {
	return func(c *Callbacks) {
		c.continueOnResponse = continueOnResponse
	}
}

// NewCallbacks creates a new Callbacks instance for agent.
func NewCallbacks(opts ...CallbacksOption) *Callbacks {
	c := &Callbacks{}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Clone returns an independent copy of c, including callback lists
// and execution options.
func (c *Callbacks) Clone() *Callbacks {
	if c == nil {
		return nil
	}
	out := &Callbacks{
		BeforeAgent:        append([]BeforeAgentCallbackStructured(nil), c.BeforeAgent...),
		AfterAgent:         append([]AfterAgentCallbackStructured(nil), c.AfterAgent...),
		continueOnError:    c.continueOnError,
		continueOnResponse: c.continueOnResponse,
	}
	return out
}

// RegisterBeforeAgent registers a before agent callback.
// Supports both old and new callback function signatures.
// Old signatures are automatically wrapped into new signatures.
func (c *Callbacks) RegisterBeforeAgent(cb any) *Callbacks {
	switch callback := cb.(type) {
	case BeforeAgentCallbackStructured:
		c.BeforeAgent = append(c.BeforeAgent, callback)
	case BeforeAgentCallback:
		wrapped := func(ctx context.Context, args *BeforeAgentArgs) (*BeforeAgentResult, error) {
			// Call old signature
			resp, err := callback(ctx, args.Invocation)
			if err != nil {
				return nil, err
			}
			if resp != nil {
				return &BeforeAgentResult{CustomResponse: resp}, nil
			}
			return &BeforeAgentResult{}, nil // Return empty result to indicate callback was executed.
		}
		c.BeforeAgent = append(c.BeforeAgent, wrapped)
	default:
		panic("unsupported callback type")
	}
	return c
}

// RegisterAfterAgent registers an after agent callback.
// Supports both old and new callback function signatures.
// Old signatures are automatically wrapped into new signatures.
func (c *Callbacks) RegisterAfterAgent(cb any) *Callbacks {
	switch callback := cb.(type) {
	case AfterAgentCallbackStructured:
		c.AfterAgent = append(c.AfterAgent, callback)
	case AfterAgentCallback:
		wrapped := func(ctx context.Context, args *AfterAgentArgs) (*AfterAgentResult, error) {
			// Call old signature
			resp, err := callback(ctx, args.Invocation, args.Error)
			if err != nil {
				return nil, err
			}
			if resp != nil {
				return &AfterAgentResult{CustomResponse: resp}, nil
			}
			return &AfterAgentResult{}, nil // Return empty result to indicate callback was executed.
		}
		c.AfterAgent = append(c.AfterAgent, wrapped)
	default:
		panic("unsupported callback type")
	}
	return c
}

// handleCallbackError processes callback error and returns whether to continue.
func (c *Callbacks) handleCallbackError(err error, firstErr *error) (shouldStop bool) {
	if err == nil {
		return false
	}
	if !c.continueOnError {
		return true
	}
	if *firstErr == nil {
		*firstErr = err
	}
	return false
}

// processCallbackResult merges a before agent callback result into acc and updates ctx.
// Returns whether to stop execution immediately.
func (c *Callbacks) processCallbackResult(
	result *BeforeAgentResult,
	ctx *context.Context,
	acc *BeforeAgentResult,
	hasResult *bool,
) (shouldStop bool) {
	if result == nil {
		return false
	}
	*hasResult = true
	if result.Context != nil {
		preserved := PreserveGraphCompletionCapture(*ctx, result.Context)
		*ctx = preserved
		acc.Context = preserved
	}
	if result.CustomResponse != nil {
		acc.CustomResponse = result.CustomResponse
		if !c.continueOnResponse {
			return true
		}
	}
	return false
}

func recoverAgentCallbackPanic(
	ctx context.Context,
	stage string,
	inv *Invocation,
	errp *error,
) {
	recovered := recover()
	if recovered == nil {
		return
	}

	stack := debug.Stack()
	log.ErrorfContext(
		ctx,
		callbackPanicLogFmt,
		stage,
		invocationID(inv),
		agentName(inv),
		recovered,
		string(stack),
	)
	*errp = fmt.Errorf(callbackPanicErrFmt, stage, recovered)
}

func (c *Callbacks) runBeforeAgentCallback(
	ctx context.Context,
	cb BeforeAgentCallbackStructured,
	args *BeforeAgentArgs,
) (result *BeforeAgentResult, err error) {
	inv := (*Invocation)(nil)
	if args != nil {
		inv = args.Invocation
	}
	defer recoverAgentCallbackPanic(ctx, beforeAgentCallbackPanic, inv, &err)
	return cb(ctx, args)
}

// finalizeBeforeAgentResult determines the final return value for before agent callbacks.
func (c *Callbacks) finalizeBeforeAgentResult(
	acc BeforeAgentResult,
	hasResult bool,
	firstErr error,
) (*BeforeAgentResult, error) {
	if c.continueOnError && firstErr != nil {
		if !hasResult {
			return nil, firstErr
		}
		out := acc
		return &out, firstErr
	}
	if !hasResult || (acc.Context == nil && acc.CustomResponse == nil) {
		return nil, nil
	}
	out := acc
	return &out, nil
}

// RunBeforeAgent runs all before agent callbacks in order.
// This method uses the new structured callback interface.
// Unless execution stops on a callback error, non-nil Context (preserving
// graph completion capture) and CustomResponse values are accumulated across
// callbacks so later empty, legacy, or partial results preserve earlier
// values. Callback-owned result structs are never mutated and their top-level
// fields are copied into the returned result; referenced payloads are not
// deep-copied.
func (c *Callbacks) RunBeforeAgent(
	ctx context.Context,
	args *BeforeAgentArgs,
) (*BeforeAgentResult, error) {
	var acc BeforeAgentResult
	var hasResult bool
	var firstErr error

	for _, cb := range c.BeforeAgent {
		result, err := c.runBeforeAgentCallback(ctx, cb, args)

		if c.handleCallbackError(err, &firstErr) {
			return nil, err
		}

		if c.processCallbackResult(result, &ctx, &acc, &hasResult) {
			out := acc
			if c.continueOnError && firstErr != nil {
				return &out, firstErr
			}
			return &out, nil
		}
	}

	return c.finalizeBeforeAgentResult(acc, hasResult, firstErr)
}

// processAfterCallbackResult merges an after agent callback result into acc and updates ctx.
// Returns whether to stop execution immediately.
func (c *Callbacks) processAfterCallbackResult(
	result *AfterAgentResult,
	ctx *context.Context,
	acc *AfterAgentResult,
	hasResult *bool,
) (shouldStop bool) {
	if result == nil {
		return false
	}
	*hasResult = true
	if result.Context != nil {
		preserved := PreserveGraphCompletionCapture(*ctx, result.Context)
		*ctx = preserved
		acc.Context = preserved
	}
	if result.CustomResponse != nil {
		acc.CustomResponse = result.CustomResponse
		if !c.continueOnResponse {
			return true
		}
	}
	return false
}

// finalizeAfterAgentResult determines the final return value for after agent callbacks.
func (c *Callbacks) finalizeAfterAgentResult(
	acc AfterAgentResult,
	hasResult bool,
	firstErr error,
) (*AfterAgentResult, error) {
	if c.continueOnError && firstErr != nil {
		if !hasResult {
			return nil, firstErr
		}
		out := acc
		return &out, firstErr
	}
	if !hasResult || (acc.Context == nil && acc.CustomResponse == nil) {
		return nil, nil
	}
	out := acc
	return &out, nil
}

func (c *Callbacks) runAfterAgentCallback(
	ctx context.Context,
	cb AfterAgentCallbackStructured,
	args *AfterAgentArgs,
) (result *AfterAgentResult, err error) {
	inv := (*Invocation)(nil)
	if args != nil {
		inv = args.Invocation
	}
	defer recoverAgentCallbackPanic(ctx, afterAgentCallbackPanic, inv, &err)
	return cb(ctx, args)
}

const afterAgentSelectionKey = "internal.afteragent.selection"

// Keep the response identity local to the callback and its send attempt.
type afterAgentSelection struct {
	response *model.Response
}

// RunAfterAgent runs all after agent callbacks in order.
// This method uses the new structured callback interface.
// Unless execution stops on a callback error, non-nil Context (preserving
// graph completion capture) and CustomResponse values are accumulated across
// callbacks so later empty, legacy, or partial results preserve earlier
// values. Callback-owned result structs are never mutated and their top-level
// fields are copied into the returned result; referenced payloads are not
// deep-copied.
func (c *Callbacks) RunAfterAgent(
	ctx context.Context,
	args *AfterAgentArgs,
) (*AfterAgentResult, error) {
	var acc AfterAgentResult
	var hasResult bool
	var firstErr error

	for _, cb := range c.AfterAgent {
		result, err := c.runAfterAgentCallback(ctx, cb, args)

		if c.handleCallbackError(err, &firstErr) {
			return nil, err
		}

		if c.processAfterCallbackResult(result, &ctx, &acc, &hasResult) {
			break
		}
	}

	if args != nil && firstErr == nil && acc.CustomResponse != nil {
		args.Invocation.SetState(afterAgentSelectionKey, afterAgentSelection{acc.CustomResponse})
		args.Invocation.DeleteState(afteragent.DeliveryFailed)
		// Distinguish explicit replacements from ordinary control events and stream chunks.
		if acc.CustomResponse.IsPartial || len(acc.CustomResponse.Choices) == 0 {
			args.Invocation.SetState(afteragent.PendingReplacement, acc.CustomResponse)
		} else {
			args.Invocation.DeleteState(afteragent.PendingReplacement)
		}
	}
	return c.finalizeAfterAgentResult(acc, hasResult, firstErr)
}
