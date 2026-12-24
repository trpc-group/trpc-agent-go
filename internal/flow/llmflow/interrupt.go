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
	errQueuedInput = errors.New("queued user input requires a new model request")
	errQueueClosed = errors.New("steering queue closed before model request")
)

type modelCycleKey struct{}

type modelCycle struct {
	control      *steer.Cycle
	cancel       context.CancelCauseFunc
	modelCtx     context.Context
	cbCtx        context.Context
	effectiveCtx context.Context
	runCtx       context.Context
	responseID   string
	cleanup      []func()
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
	if !receipt.IsAttached(inv) {
		return nil, errors.New("active steering requires a Runner-managed invocation with event receipts")
	}
	val, err := receipt.EmitAndWaitValue(ctx, inv, out, evt, timeout)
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
		cycle := &modelCycle{
			control:      control,
			cancel:       cancel,
			modelCtx:     modelCtx,
			effectiveCtx: modelCtx,
			runCtx:       ctx,
		}
		return context.WithValue(modelCtx, modelCycleKey{}, cycle), cycle, nil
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
	for _, cleanup := range cycle.cleanup {
		cleanup()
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
	if *err != nil && !errors.Is(*err, context.Canceled) {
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

func bridgeBeforeModelContext(
	modelLifetime context.Context,
	cbCtx context.Context,
) context.Context {
	cycle, ok := modelLifetime.Value(modelCycleKey{}).(*modelCycle)
	if !ok || cycle == nil {
		return cbCtx
	}
	if cbCtx == modelLifetime {
		cycle.effectiveCtx = cbCtx
		return cbCtx
	}
	cycle.cbCtx = cbCtx
	bridgedCtx, cancel := context.WithCancelCause(cbCtx)
	stop := context.AfterFunc(modelLifetime, func() {
		cancel(context.Cause(modelLifetime))
	})
	cycle.cleanup = append(cycle.cleanup, func() {
		stop()
		cancel(context.Canceled)
	})
	if modelLifetime.Err() != nil {
		cancel(context.Cause(modelLifetime))
	}
	cycle.effectiveCtx = bridgedCtx
	return bridgedCtx
}

func responseContext(modelCtx context.Context, cycle *modelCycle) context.Context {
	if cycle == nil {
		return modelCtx
	}
	cycle.effectiveCtx = modelCtx
	return context.WithValue(modelCtx, modelCycleKey{}, cycle)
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
		p.cycle.effectiveCtx = updatedCtx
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
	if response != nil && response.Error != nil && !p.isSteeringCancellation(response.Error) {
		*p.err = fmt.Errorf("model response: %s", response.Error.Message)
	}
	return true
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
		postprocessBaseCtx = appender.WithActiveFallback(appender.Retain(postprocessBaseCtx, p.invocation))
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
		for {
			select {
			case <-ctx.Done():
				return
			case resp, ok := <-responseChan:
				if !ok || !yield(resp) {
					return
				}
			}
		}
	})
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
func (p *streamingResponseProcessor) isSteeringCancellation(
	err *model.ResponseError,
) bool {
	if p.cycle == nil || !p.cycle.preempted() {
		return false
	}
	if err.Type == model.ErrorTypeCancelled {
		return !strings.Contains(err.Message, context.DeadlineExceeded.Error())
	}
	if err.Type != model.ErrorTypeStreamError && err.Type != model.ErrorTypeAPIError {
		return false
	}
	return err.Message == context.Canceled.Error() ||
		strings.HasSuffix(err.Message, ": "+context.Canceled.Error())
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
