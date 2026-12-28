//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package llmflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/callbackctx"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/calllimit"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/processor"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

var (
	errQueuedInput        = errors.New("queued user input requires a new model request")
	errQueueClosed        = errors.New("steering queue closed before model request")
	errLocalModelStop     = errors.New("model generation stopped locally")
	channelCleanupTimeout = 5 * time.Second
)

type modelResponseError struct {
	respErr *model.ResponseError
}

func newModelResponseError(resp *model.Response) error {
	if resp == nil || resp.Error == nil {
		return nil
	}
	cloned := resp.Clone()
	if cloned == nil || cloned.Error == nil {
		return nil
	}
	return &modelResponseError{respErr: cloned.Error}
}

func (e *modelResponseError) Error() string {
	if e == nil || e.respErr == nil {
		return ""
	}
	return e.respErr.Message
}

type modelCycleKey struct{}
type afterBridgeTokenKey struct{}

type modelCycle struct {
	control            *steer.Cycle
	cancel             context.CancelCauseFunc
	modelCtx           context.Context
	cbCtx              context.Context
	effectiveCtx       context.Context
	runCtx             context.Context
	responseID         string
	drainErr           error
	cleanupErr         error
	modelBridgeCleanup []func()
	afterBridgeStop    func()
	afterBridgeCancel  context.CancelCauseFunc
	afterBridgeToken   *int
}

func contextCanceledByOtherCause(ctx context.Context) bool {
	return ctx != nil && ctx.Err() != nil &&
		!errors.Is(context.Cause(ctx), steer.ErrPreempted)
}

func (c *modelCycle) preempted() bool {
	if c == nil || !c.control.Interrupted() {
		return false
	}
	if c.runCtx != nil && c.runCtx.Err() != nil {
		return false
	}
	if contextCanceledByOtherCause(c.modelCtx) ||
		contextCanceledByOtherCause(c.cbCtx) ||
		contextCanceledByOtherCause(c.effectiveCtx) {
		return false
	}
	return true
}

// lifetimeContext preserves callback context values without inheriting
// cancellation from the model request sub-context.
type lifetimeContext struct {
	context.Context
	values context.Context
}

func (c lifetimeContext) Value(key any) any {
	if value := c.values.Value(key); value != nil {
		return value
	}
	return c.Context.Value(key)
}

func contextWithRunLifetime(lifetime, values context.Context) context.Context {
	return lifetimeContext{
		Context: lifetime,
		values:  context.WithoutCancel(values),
	}
}

func (f *Flow) prepareActiveSteering(inv *agent.Invocation) error {
	if !f.interruptOnUserMessage {
		return nil
	}
	steer.EnableInterrupt(inv)
	if err := steer.VerifyInitialInputs(inv); err != nil {
		steer.Fail(inv, err)
		return err
	}
	return nil
}

func emitAndWaitForSteer(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
) error {
	_, err := emitAndWaitForSteerValue(ctx, inv, out, evt, timeout)
	return err
}

func emitAndWaitForSteerValue(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
) (any, error) {
	tracker := receipt.FromInvocation(inv)
	if tracker == nil {
		return nil, errors.New("active steering requires a Runner-managed invocation with event receipts")
	}
	val, err := tracker.EmitAndWaitValue(ctx, inv, out, evt, timeout)
	if err != nil {
		steer.Fail(inv, err)
	}
	return val, err
}

func (f *Flow) emitSteeringError(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	err error,
) {
	if !steer.Enabled(inv) || err == nil || ctx.Err() != nil {
		return
	}
	_ = agent.EmitEvent(
		ctx,
		inv,
		out,
		event.NewErrorEvent(
			inv.InvocationID,
			inv.AgentName,
			model.ErrorTypeFlowError,
			err.Error(),
		),
	)
}

func shouldContinueSteeredRun(
	ctx context.Context,
	inv *agent.Invocation,
	err error,
) bool {
	return errors.Is(err, errQueuedInput) && ctx.Err() == nil && !inv.EndInvocation
}

func beginModelCycle(
	ctx context.Context,
	inv *agent.Invocation,
) (context.Context, *modelCycle, error) {
	if !steer.Enabled(inv) {
		return ctx, nil, nil
	}
	if err := steer.Err(inv); err != nil {
		return ctx, nil, err
	}
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	modelCtx, cancel := context.WithCancelCause(ctx)
	control, status, failErr := steer.BeginModel(inv, cancel)
	switch status {
	case steer.BeginReady:
		if _, finalizing := calllimit.PreviewForLLM(inv, inv.MaxLLMCalls); finalizing {
			// A call-limit finalization call is a bounded terminal summary
			// step and must not be preempted once started. Commit the cycle
			// before calling the model; if queued input raced in first,
			// consume it before spending the finalization call budget.
			if !control.Accept() {
				control.End()
				cancel(nil)
				if err := steer.Err(inv); err != nil {
					return ctx, nil, err
				}
				return ctx, nil, errQueuedInput
			}
		}
		cycle := &modelCycle{
			control:      control,
			cancel:       cancel,
			modelCtx:     modelCtx,
			effectiveCtx: modelCtx,
			runCtx:       ctx,
		}
		cycleCtx := context.WithValue(modelCtx, modelCycleKey{}, cycle)
		cycleCtx = callbackctx.WithRebinder(cycleCtx, cycle.rebindBeforeModel)
		cycle.effectiveCtx = cycleCtx
		return cycleCtx, cycle, nil
	case steer.BeginPending:
		cancel(nil)
		return ctx, nil, errQueuedInput
	case steer.BeginClosed:
		cancel(nil)
		return ctx, nil, errQueueClosed
	case steer.BeginFailed:
		cancel(nil)
		return ctx, nil, failErr
	default:
		cancel(nil)
		return ctx, nil, fmt.Errorf("unexpected steering begin status: %d", status)
	}
}

func finishModelCycle(
	runCtx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	cycle *modelCycle,
	err *error,
) {
	if cycle == nil {
		return
	}
	cycle.control.End()
	// Snapshot effective cancellation state before our own cleanup cancels
	// modelCtx so we can attribute exit cause without guessing from strings.
	preempted := cycle.preempted()
	effectiveErr := cycle.effectiveCtx.Err()
	if *err == nil && effectiveErr != nil {
		*err = effectiveErr
	}
	cycle.cancel(context.Canceled)
	cycle.runCleanups()
	// Error precedence:
	// 1. Existing non-preemption error (callback, validation, or provider error)
	//    must never be overwritten by drain or cleanup errors.
	// 2. Buffered independent provider error observed while draining takes
	//    precedence over steering preemption and cleanup timeout.
	// 3. Cleanup timeout blocks starting an overlapping M2.
	// 4. Recorded Runner/receipt failure (steer.Err).
	if *err != nil && !isPurePreemptionError(*err) {
		return
	}
	if cycle.drainErr != nil {
		*err = cycle.drainErr
		return
	}
	if cycle.cleanupErr != nil {
		*err = cycle.cleanupErr
		return
	}
	if failure := steer.Err(inv); failure != nil {
		*err = failure
		return
	}
	_, stopped := agent.AsStopError(*err)
	if stopped ||
		!preempted ||
		runCtx.Err() != nil ||
		inv.EndInvocation ||
		calllimit.Active(inv) {
		return
	}
	if !isPurePreemptionError(*err) {
		return
	}
	marker := event.NewResponseEvent(
		inv.InvocationID,
		inv.AgentName,
		&model.Response{
			ID:     cycle.responseID,
			Object: model.ObjectTypeModelInterrupted,
		},
	)
	if emitErr := emitAndWaitForSteer(
		runCtx,
		inv,
		out,
		marker,
		flowEventWaitTimeout(runCtx),
	); emitErr != nil {
		*err = emitErr
		return
	}
	*err = errQueuedInput
}

func (f *Flow) callSteeredLLM(
	ctx context.Context,
	inv *agent.Invocation,
	req *model.Request,
	provider model.Model,
) (context.Context, model.Seq[*model.Response], bool, *modelCycle, error) {
	ctx, cycle, err := beginModelCycle(ctx, inv)
	if err != nil {
		return ctx, nil, false, cycle, err
	}
	ctx, seq, called, err := f.callLLM(ctx, inv, req, provider)
	return ctx, seq, called, cycle, err
}

func (c *modelCycle) runCleanups() {
	if c.afterBridgeStop != nil {
		c.afterBridgeStop()
		c.afterBridgeStop = nil
	}
	if c.afterBridgeCancel != nil {
		c.afterBridgeCancel(context.Canceled)
		c.afterBridgeCancel = nil
	}
	for _, cleanup := range c.modelBridgeCleanup {
		cleanup()
	}
	c.modelBridgeCleanup = nil
}

// isPurePreemptionError reports whether err contains only cancellation /
// steering preemption errors and no independent failure. Multi-error trees
// (such as errors.Join(ctx.Err(), independentErr)) return false when any child
// is an independent error.
func isPurePreemptionError(err error) bool {
	if err == nil || err == context.Canceled || err == steer.ErrPreempted {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		hasChild := false
		for _, child := range multi.Unwrap() {
			if child == nil {
				continue
			}
			hasChild = true
			if !isPurePreemptionError(child) {
				return false
			}
		}
		return hasChild
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return isPurePreemptionError(wrapped)
	}
	return false
}

func (c *modelCycle) rebindBeforeModel(cbCtx context.Context) context.Context {
	if c == nil || cbCtx == nil || cbCtx == c.effectiveCtx {
		return cbCtx
	}
	c.cbCtx = cbCtx
	if cbCtx.Done() != nil && c.effectiveCtx != nil && cbCtx.Done() == c.effectiveCtx.Done() {
		if callbackctx.Rebinder(cbCtx) == nil {
			cbCtx = callbackctx.WithRebinder(cbCtx, c.rebindBeforeModel)
		}
		c.effectiveCtx = cbCtx
		return cbCtx
	}
	bridgedCtx, cancel := context.WithCancelCause(cbCtx)
	stop := context.AfterFunc(c.modelCtx, func() {
		cancel(context.Cause(c.modelCtx))
	})
	c.modelBridgeCleanup = append(c.modelBridgeCleanup, func() {
		stop()
		cancel(context.Canceled)
	})
	if c.modelCtx.Err() != nil {
		cancel(context.Cause(c.modelCtx))
	}
	bridgedCtx = context.WithValue(bridgedCtx, modelCycleKey{}, c)
	bridgedCtx = callbackctx.WithRebinder(bridgedCtx, c.rebindBeforeModel)
	c.effectiveCtx = bridgedCtx
	return bridgedCtx
}

func (c *modelCycle) rebindAfterModel(cbCtx context.Context) context.Context {
	if c == nil || cbCtx == nil || cbCtx == c.effectiveCtx {
		return cbCtx
	}
	c.cbCtx = cbCtx
	if cbCtx.Done() != nil && c.effectiveCtx != nil && cbCtx.Done() == c.effectiveCtx.Done() {
		if callbackctx.Rebinder(cbCtx) == nil {
			cbCtx = callbackctx.WithRebinder(cbCtx, c.rebindAfterModel)
		}
		c.effectiveCtx = cbCtx
		return cbCtx
	}
	if c.afterBridgeStop != nil {
		c.afterBridgeStop()
		c.afterBridgeStop = nil
	}
	if c.afterBridgeCancel != nil {
		if cbCtx.Value(afterBridgeTokenKey{}) != c.afterBridgeToken {
			c.afterBridgeCancel(context.Canceled)
		} else {
			prevCancel := c.afterBridgeCancel
			c.modelBridgeCleanup = append(c.modelBridgeCleanup, func() {
				prevCancel(context.Canceled)
			})
		}
		c.afterBridgeCancel = nil
	}
	bridgedCtx, cancel := context.WithCancelCause(cbCtx)
	stop := context.AfterFunc(c.modelCtx, func() {
		cancel(context.Cause(c.modelCtx))
	})
	token := new(int)
	c.afterBridgeStop = func() { stop() }
	c.afterBridgeCancel = cancel
	c.afterBridgeToken = token
	if c.modelCtx.Err() != nil {
		cancel(context.Cause(c.modelCtx))
	}
	bridgedCtx = context.WithValue(bridgedCtx, afterBridgeTokenKey{}, token)
	bridgedCtx = context.WithValue(bridgedCtx, modelCycleKey{}, c)
	bridgedCtx = callbackctx.WithRebinder(bridgedCtx, c.rebindAfterModel)
	c.effectiveCtx = bridgedCtx
	return bridgedCtx
}

func bridgeBeforeModelContext(
	modelLifetime context.Context,
	cbCtx context.Context,
) context.Context {
	cycle, ok := modelLifetime.Value(modelCycleKey{}).(*modelCycle)
	if !ok || cycle == nil {
		return cbCtx
	}
	return cycle.rebindBeforeModel(cbCtx)
}

func responseContext(modelCtx context.Context, cycle *modelCycle) context.Context {
	if cycle == nil {
		return modelCtx
	}
	ctx := context.WithValue(modelCtx, modelCycleKey{}, cycle)
	ctx = callbackctx.WithRebinder(ctx, cycle.rebindAfterModel)
	cycle.effectiveCtx = ctx
	return ctx
}

func responseCommitsDecision(response *model.Response) bool {
	if response == nil || response.IsPartial {
		return false
	}
	return response.Done ||
		response.Error != nil ||
		response.IsToolCallResponse() ||
		providerdata.ResponseRequestsActions(response)
}

func (p *streamingResponseProcessor) updateCallbackContext(
	updatedCtx context.Context,
) {
	if p.cycle != nil && updatedCtx != p.ctx {
		updatedCtx = p.cycle.rebindAfterModel(updatedCtx)
	}
	p.ctx = updatedCtx
}

func (p *streamingResponseProcessor) stopForInterruptedResponse(
	response *model.Response,
) bool {
	if p.cycle == nil {
		return false
	}
	if response != nil && response.ID != "" {
		p.cycle.responseID = response.ID
	}
	if !p.cycle.control.Interrupted() {
		return false
	}
	if response != nil && response.Error != nil && !isSteeringCancellation(p.cycle, response.Error) {
		*p.err = newModelResponseError(response)
	}
	return true
}

func (p *streamingResponseProcessor) capturePreCallbackModelError(
	response *model.Response,
) error {
	if p.cycle == nil || response == nil || response.Error == nil {
		return nil
	}
	if isSteeringCancellation(p.cycle, response.Error) {
		return nil
	}
	return newModelResponseError(response)
}

func (p *streamingResponseProcessor) resolveAfterModelCallbackError(
	cbErr error,
	preCallbackModelErr error,
) error {
	if preCallbackModelErr == nil || p.cycle == nil || !p.cycle.preempted() {
		return cbErr
	}
	if p.cycle.runCtx != nil && p.cycle.runCtx.Err() != nil {
		return cbErr
	}
	if !isPurePreemptionError(cbErr) {
		return cbErr
	}
	return preCallbackModelErr
}

func (p *streamingResponseProcessor) acceptModelResponse(
	response *model.Response,
) bool {
	if p.cycle == nil || !responseCommitsDecision(response) {
		return true
	}
	return p.cycle.control.Accept()
}

func (p *streamingResponseProcessor) shouldSkipOrRejectResponse(
	response *model.Response,
) bool {
	return p.stopForInterruptedResponse(response) || !p.acceptModelResponse(response)
}

func (p *streamingResponseProcessor) postprocessResponse(
	eventInvocation *agent.Invocation,
	response *model.Response,
	sourceID string,
	traceDetails bool,
) error {
	postprocessBaseCtx := p.ctx
	if p.cycle != nil {
		// Accepted tool batches and provider actions execute under the Run
		// lifetime. Keep this bridge local so p.ctx does not grow per chunk,
		// and freeze the retained Runner appender plus active fail-closed
		// policy before tools start so post-cleanup fallbacks never downgrade
		// to default mode.
		postprocessBaseCtx = contextWithRunLifetime(p.cycle.runCtx, p.ctx)
		postprocessBaseCtx = appender.WithActiveFallback(appender.Retain(postprocessBaseCtx, p.invocation), p.invocation)
	}
	postprocessCtx := processor.WithProviderActionSource(postprocessBaseCtx, sourceID)
	p.flow.postprocessWithLatencySpans(
		postprocessCtx,
		eventInvocation,
		p.llmRequest,
		response,
		p.eventChan,
		traceDetails,
	)
	if err := agent.CheckContextCancelled(postprocessBaseCtx); err != nil {
		return err
	}
	return steer.Err(p.invocation)
}

func channelResponseSeq(
	ctx context.Context,
	invocation *agent.Invocation,
	responseChan <-chan *model.Response,
) model.Seq[*model.Response] {
	return normalizeResponseIDs(func(yield func(*model.Response) bool) {
		if !steer.Enabled(invocation) {
			for resp := range responseChan {
				if !yield(resp) {
					return
				}
			}
			return
		}
		cycle, _ := ctx.Value(modelCycleKey{}).(*modelCycle)
		for {
			select {
			case <-ctx.Done():
				drainInterruptedChannel(ctx, cycle, responseChan)
				return
			case resp, ok := <-responseChan:
				if !ok {
					return
				}
				if !yield(resp) {
					if cycle != nil {
						if cycle.control.EndInterrupted() {
							cycle.cancel(steer.ErrPreempted)
						} else {
							cycle.cancel(errLocalModelStop)
						}
					}
					drainInterruptedChannel(ctx, cycle, responseChan)
					return
				}
			}
		}
	})
}

// drainInterruptedChannel stops forwarding and drains a channel-based model's
// responseChan until the producer closes it, bounded by runCtx and
// channelCleanupTimeout, so M2 never overlaps M1's cleanup. While draining, it
// preserves the first independent provider ResponseError frame so buffered
// upstream failures are never masked by preemption. If the producer ignores
// cancellation and fails to close in time, cycle.cleanupErr records a failure
// instead of launching an overlapping M2.
func drainInterruptedChannel(
	ctx context.Context,
	cycle *modelCycle,
	responseChan <-chan *model.Response,
) {
	runCtx := ctx
	if cycle != nil && cycle.runCtx != nil {
		runCtx = cycle.runCtx
	}
	if runCtx.Err() != nil {
		return
	}
	timeout := channelCleanupTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case resp, ok := <-responseChan:
			if !ok {
				return
			}
			if resp != nil && resp.Error != nil && cycle != nil && cycle.drainErr == nil {
				if !isSteeringCancellation(cycle, resp.Error) {
					cycle.drainErr = newModelResponseError(resp)
				}
			}
		case <-runCtx.Done():
			return
		case <-timer.C:
			if cycle != nil && cycle.cleanupErr == nil {
				cycle.cleanupErr = errors.New("timed out waiting for interrupted model channel to close")
			}
			return
		}
	}
}

func (f *Flow) handleRunStepError(
	ctx context.Context,
	invocation *agent.Invocation,
	eventChan chan<- *event.Event,
	err error,
) {
	steer.Close(invocation)
	// Preserve graceful Run cancellation. With active steering enabled,
	// a request-local cancellation while the Run is still live is an
	// error; successful steering preemption was already handled above.
	if errors.Is(err, context.Canceled) && (!steer.Enabled(invocation) || ctx.Err() != nil) {
		log.DebugfContext(
			ctx,
			"Flow context canceled for agent %s; exiting "+
				"without error",
			invocation.AgentName,
		)
		return
	}
	var errorEvent *event.Event
	var modelErr *modelResponseError
	if _, ok := agent.AsStopError(err); ok {
		errorEvent = event.NewErrorEvent(
			invocation.InvocationID,
			invocation.AgentName,
			agent.ErrorTypeStopAgentError,
			err.Error(),
		)
		log.ErrorfContext(
			ctx,
			"Flow step stopped for agent %s: %v",
			invocation.AgentName,
			err,
		)
	} else if errors.As(err, &modelErr) && modelErr.respErr != nil {
		errorEvent = event.NewErrorEvent(
			invocation.InvocationID,
			invocation.AgentName,
			modelErr.respErr.Type,
			modelErr.respErr.Message,
		)
		if cloned := (&model.Response{Error: modelErr.respErr}).Clone(); cloned != nil && cloned.Error != nil {
			errorEvent.Response.Error = cloned.Error
		}
		log.ErrorfContext(
			ctx,
			"Flow step failed for agent %s: %v",
			invocation.AgentName,
			err,
		)
	} else {
		// Send error event through channel instead of just logging.
		errorEvent = event.NewErrorEvent(
			invocation.InvocationID,
			invocation.AgentName,
			model.ErrorTypeFlowError,
			err.Error(),
		)
		log.ErrorfContext(
			ctx,
			"Flow step failed for agent %s: %v",
			invocation.AgentName,
			err,
		)
	}
	agent.EmitEvent(ctx, invocation, eventChan, errorEvent)
}

// isSteeringCancellation checks whether a provider ResponseError can be
// attributed to our steering preemption rather than an independent API error,
// callback cancellation, or timeout.
func isSteeringCancellation(
	cycle *modelCycle,
	err *model.ResponseError,
) bool {
	if cycle == nil || !cycle.preempted() || err == nil {
		return false
	}
	if (err.Code != nil && strings.TrimSpace(*err.Code) != "") ||
		(err.Param != nil && strings.TrimSpace(*err.Param) != "") {
		return false
	}
	if err.Type == model.ErrorTypeCancelled {
		return !strings.Contains(err.Message, context.DeadlineExceeded.Error())
	}
	if err.Type == model.ErrorTypeStreamError {
		return isCancelErrorMessage(err.Message)
	}
	if err.Type == model.ErrorTypeAPIError {
		return err.Message == context.Canceled.Error() ||
			err.Message == steer.ErrPreempted.Error() ||
			strings.HasSuffix(err.Message, ": "+steer.ErrPreempted.Error()) ||
			isHTTPTransportCancelMessage(err.Message)
	}
	return false
}

func isCancelErrorMessage(msg string) bool {
	return msg == context.Canceled.Error() ||
		msg == steer.ErrPreempted.Error() ||
		strings.HasSuffix(msg, ": "+context.Canceled.Error()) ||
		strings.HasSuffix(msg, ": "+steer.ErrPreempted.Error())
}

// isHTTPTransportCancelMessage matches Go net/http url.Error cancellation
// messages (for example, `Post "https://...": context canceled` or
// `Post "https://...": model generation interrupted by queued user message`)
// produced when non-streaming adapters surface client cancellation as
// ErrorTypeAPIError, without misclassifying arbitrary upstream API errors that
// happen to end with `: context canceled`.
func isHTTPTransportCancelMessage(msg string) bool {
	if !strings.HasSuffix(msg, `": `+context.Canceled.Error()) &&
		!strings.HasSuffix(msg, `": `+steer.ErrPreempted.Error()) {
		return false
	}
	for _, prefix := range []string{`Post "`, `Get "`, `Put "`, `Delete "`, `Patch "`, `Head "`} {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}

// snapshotFlowLastEvent returns a Flow-owned event snapshot so Flow's loop
// exit checks and telemetry never read back the mutable event handed off to
// Runner and downstream plugins.
func snapshotFlowLastEvent(
	emitted *event.Event,
	privateResponse *model.Response,
) *event.Event {
	if emitted == nil {
		return nil
	}
	snapshot := *emitted
	snapshot.StateDelta = nil
	snapshot.Extensions = nil
	snapshot.LongRunningToolIDs = nil
	if privateResponse == nil || !privateResponse.IsPartial {
		snapshot.Response = privateResponse
		return &snapshot
	}
	rsp := &model.Response{
		ID:        privateResponse.ID,
		Object:    privateResponse.Object,
		Created:   privateResponse.Created,
		Model:     privateResponse.Model,
		Timestamp: privateResponse.Timestamp,
		Done:      privateResponse.Done,
		IsPartial: true,
	}
	if privateResponse.Usage != nil {
		usage := *privateResponse.Usage
		rsp.Usage = &usage
	}
	if privateResponse.Error != nil {
		errCopy := *privateResponse.Error
		rsp.Error = &errCopy
	}
	snapshot.Response = rsp
	return &snapshot
}
