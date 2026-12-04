//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"context"
	"errors"
	"fmt"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	defaultTerminalEventTimeout = 500 * time.Millisecond
	defaultPromptCancelTimeout  = time.Second
	defaultPromptDeliveryStop   = 500 * time.Millisecond
)

var errPromptCancelUnconfirmed = errors.New("acpagent: prompt cancellation was not confirmed")

type promptResult struct {
	response acpsdk.PromptResponse
	err      error
}

func promptContentFromMessage(message model.Message) ([]acpsdk.ContentBlock, error) {
	blocks := make([]acpsdk.ContentBlock, 0, 1+len(message.ContentParts))
	if message.Content != "" {
		blocks = append(blocks, acpsdk.TextBlock(message.Content))
	}
	for index, part := range message.ContentParts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text != nil && *part.Text != "" {
				blocks = append(blocks, acpsdk.TextBlock(*part.Text))
			}
		case model.ContentTypeFile:
			if part.File == nil {
				return nil, fmt.Errorf("acpagent: content part %d has no file", index)
			}
			if part.File.URL == "" {
				return nil, fmt.Errorf(
					"acpagent: content part %d file has no resource link URL",
					index,
				)
			}
			name := part.File.Name
			if name == "" {
				name = part.File.URL
			}
			block := acpsdk.ResourceLinkBlock(name, part.File.URL)
			if part.File.MimeType != "" {
				mimeType := part.File.MimeType
				block.ResourceLink.MimeType = &mimeType
			}
			blocks = append(blocks, block)
		default:
			return nil, fmt.Errorf(
				"acpagent: content part %d type %q is not supported",
				index,
				part.Type,
			)
		}
	}
	if len(blocks) == 0 {
		return nil, errors.New("acpagent: invocation prompt is empty")
	}
	return blocks, nil
}

func (a *ACPAgent) runPrompt(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	content []acpsdk.ContentBlock,
	out chan<- *event.Event,
) {
	defer close(out)
	started := time.Now()
	fields := acpSessionLogFields(session)
	if invocation != nil {
		fields = append(fields, "invocation_id", invocation.InvocationID)
	}
	debugContext(
		ctx,
		"acpagent: prompt started",
		append(fields, "content_blocks", len(content))...,
	)
	session, err := a.acquirePromptSession(ctx, invocation, session)
	if err != nil {
		a.emitTerminalError(ctx, invocation, session, out, err)
		return
	}
	defer session.releasePrompt()
	fields = acpSessionLogFields(session)
	if invocation != nil {
		fields = append(fields, "invocation_id", invocation.InvocationID)
	}

	turnCtx, cancel := context.WithCancel(ctx)
	promptCtx, promptCancel := promptRPCContext(ctx, session.process)
	turn := newActiveTurn(turnCtx, invocation, cancel)
	turns := session.process.activeTurns
	turns.set(session.id, turn)
	defer func() {
		turns.clear(session.id, turn)
		cancel()
	}()
	promptResults := make(chan promptResult, 1)
	promptDone := make(chan struct{})
	promptStarted := false
	promptCompleted := false
	defer func() {
		if promptStarted && !promptCompleted {
			if err := a.cancelPromptAndWait(
				ctx,
				invocation,
				session,
				promptResults,
			); err != nil {
				warnContext(
					ctx,
					"acpagent: prompt cancellation cleanup failed",
					append(fields, "error", err)...,
				)
			}
		}
		promptCancel()
	}()
	deliveryCtx, deliveryCancel := context.WithCancel(ctx)
	deliveryWatcherDone := watchPromptDelivery(
		deliveryCtx,
		turn,
		session.process.ctx,
		promptDone,
		deliveryCancel,
	)
	defer func() {
		deliveryCancel()
		<-deliveryWatcherDone
	}()
	cancelOverflowedPrompt := func(emitTerminal bool) {
		cancel()
		if err := a.cancelPromptAndWait(
			ctx,
			invocation,
			session,
			promptResults,
		); err != nil {
			warnContext(
				ctx,
				"acpagent: overflow prompt cancellation cleanup failed",
				append(fields, "error", err)...,
			)
		}
		promptCompleted = true
		if emitTerminal {
			a.emitTerminalError(ctx, invocation, session, out, errSessionUpdateOverflow)
		}
	}

	call := metaCallFromInvocation(invocation)
	call.acpSessionID = string(session.id)
	meta, err := a.connections.providerMeta(
		turnCtx,
		call,
		MetaOperationSessionPrompt,
		MetaTargetRequest,
	)
	if err != nil {
		a.emitTerminalError(ctx, invocation, session, out, err)
		return
	}
	if err := ctx.Err(); err != nil {
		a.emitTerminalError(ctx, invocation, session, out, err)
		return
	}
	promptStarted = true
	go func() {
		response, err := session.process.connection.Prompt(promptCtx, acpsdk.PromptRequest{
			SessionId: session.id,
			Prompt:    content,
			Meta:      meta,
		})
		promptResults <- promptResult{response: response, err: err}
		close(promptDone)
	}()

	translator := newSessionUpdateTranslator(
		invocation.InvocationID,
		a.config.Name,
	)
	for {
		select {
		case <-ctx.Done():
			a.emitTerminalError(ctx, invocation, session, out, promptContextError(ctx))
			return
		case <-turn.overflowed():
			cancelOverflowedPrompt(true)
			return
		case notification := <-turn.updates:
			updates, err := translator.translate(notification)
			if err != nil {
				a.emitTerminalError(ctx, invocation, session, out, err)
				return
			}
			for _, update := range updates {
				if err := a.emitEvent(deliveryCtx, invocation, session, out, update); err != nil {
					if promptSignalClosed(promptDone) {
						promptCompleted = true
					}
					if turn.hasOverflowed() {
						cancelOverflowedPrompt(true)
					}
					return
				}
			}
		case result := <-promptResults:
			promptCompleted = true
			if ctx.Err() != nil {
				a.emitTerminalError(ctx, invocation, session, out, promptContextError(ctx))
				return
			}
			if a.drainPromptResultUpdates(
				ctx,
				deliveryCtx,
				invocation,
				session,
				turn,
				translator,
				out,
			) {
				return
			}
			if result.err != nil {
				terminalErr := result.err
				if ctx.Err() == nil {
					if processErr := session.process.failureWithin(
						200 * time.Millisecond,
					); processErr != nil {
						terminalErr = processErr
					}
				}
				if turnErr := turn.failureError(); turnErr != nil {
					terminalErr = turnErr
				}
				a.emitTerminalError(ctx, invocation, session, out, terminalErr)
				return
			}
			a.connections.observerMeta(
				ctx,
				call,
				MetaOperationSessionPrompt,
				MetaSourceResponse,
				result.response.Meta,
			)
			final := translator.finalEvent(result.response)
			if err := a.emitEvent(deliveryCtx, invocation, session, out, final); err != nil {
				return
			}
			completionFields := append(
				fields,
				"duration", time.Since(started),
				"stop_reason", string(result.response.StopReason),
				"text_bytes", len(translator.text.String()),
				"reasoning_bytes", len(translator.reasoning.String()),
				"tool_count", len(translator.tools),
			)
			if result.response.Usage != nil {
				completionFields = append(
					completionFields,
					"input_tokens", result.response.Usage.InputTokens,
					"output_tokens", result.response.Usage.OutputTokens,
					"total_tokens", result.response.Usage.TotalTokens,
				)
			}
			debugContext(ctx, "acpagent: prompt completed", completionFields...)
			return
		}
	}
}

func (a *ACPAgent) drainPromptResultUpdates(
	ctx context.Context,
	deliveryCtx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	turn *activeTurn,
	translator *sessionUpdateTranslator,
	out chan<- *event.Event,
) bool {
	for {
		select {
		case notification := <-turn.updates:
			updates, err := translator.translate(notification)
			if err != nil {
				a.emitTerminalError(ctx, invocation, session, out, err)
				return true
			}
			for _, update := range updates {
				if err := a.emitEvent(deliveryCtx, invocation, session, out, update); err != nil {
					if turn.hasOverflowed() {
						a.emitTerminalError(
							ctx,
							invocation,
							session,
							out,
							errSessionUpdateOverflow,
						)
					}
					return true
				}
			}
		default:
			if turn.hasOverflowed() {
				a.emitTerminalError(
					ctx,
					invocation,
					session,
					out,
					errSessionUpdateOverflow,
				)
				return true
			}
			return false
		}
	}
}

func (a *ACPAgent) acquirePromptSession(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
) (*acpSession, error) {
	const maxAttempts = 2
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err := session.acquirePrompt(ctx)
		if err == nil {
			if a.promptBindingCurrent(session) {
				return session, nil
			}
			session.releasePrompt()
			err = errSessionRetired
		}
		if !errors.Is(err, errSessionRetired) {
			return nil, err
		}
		next, acquireErr := a.acquireSession(ctx, invocation)
		if acquireErr != nil {
			return nil, errors.Join(errSessionRetired, acquireErr)
		}
		session = next
	}
	return nil, errSessionRetired
}

func (a *ACPAgent) promptBindingCurrent(session *acpSession) bool {
	if a == nil || session == nil || session.retired.Load() {
		return false
	}
	if a.sessions == nil || !a.sessions.isCurrent(session) {
		return false
	}
	if a.connections == nil || session.process == nil {
		return false
	}
	return a.connections.currentProcess() == session.process &&
		session.generation == session.process.generation
}

func (a *ACPAgent) cancelPromptAndWait(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	promptResults <-chan promptResult,
) error {
	select {
	case <-promptResults:
		return nil
	default:
	}

	cancelCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		defaultPromptCancelTimeout,
	)
	defer cancel()

	cancelWrite := make(chan error, 1)
	go func() {
		cancelWrite <- session.process.connection.Cancel(
			cancelCtx,
			acpsdk.CancelNotification{SessionId: session.id},
		)
	}()

	cancelWriteCh := (<-chan error)(cancelWrite)
	promptResultsCh := promptResults
	var cancelWriteErr error
	for cancelWriteCh != nil || promptResultsCh != nil {
		select {
		case cancelWriteErr = <-cancelWriteCh:
			cancelWriteCh = nil
		case <-promptResultsCh:
			promptResultsCh = nil
		case <-cancelCtx.Done():
			if promptResultsCh != nil {
				select {
				case <-promptResultsCh:
					promptResultsCh = nil
				default:
				}
			}
			if cancelWriteCh != nil {
				select {
				case cancelWriteErr = <-cancelWriteCh:
					cancelWriteCh = nil
				default:
				}
			}
			if cancelWriteCh == nil && promptResultsCh == nil {
				return nil
			}

			reason := fmt.Errorf("%w: %s", errPromptCancelUnconfirmed, cancelCtx.Err())
			switch {
			case cancelWriteCh != nil:
				err := errors.Join(reason, errors.New("session/cancel write did not finish"))
				return a.retireUnconfirmedPrompt(
					ctx,
					invocation,
					session,
					err,
				)
			case cancelWriteErr != nil:
				err := errors.Join(reason, cancelWriteErr)
				return a.retireUnconfirmedPrompt(
					ctx,
					invocation,
					session,
					err,
				)
			default:
				return a.quarantinePromptSession(
					ctx,
					invocation,
					session,
					reason,
				)
			}
		}
	}
	return nil
}

func (a *ACPAgent) quarantinePromptSession(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	reason error,
) error {
	call := metaCallFromInvocation(invocation)
	call.acpSessionID = string(session.id)
	closeErr, _ := a.closeACPSessionBounded(
		ctx,
		call,
		session.process,
		session.id,
	)
	if closeErr == nil {
		session.retire()
		a.sessions.remove(session.key, session)
		clearErr := a.clearPromptSessionState(ctx, invocation, session)
		fields := append(acpSessionLogFields(session), "reason", reason)
		if clearErr != nil {
			fields = append(fields, "session_state_error", clearErr)
		}
		infoContext(
			ctx,
			"acpagent: closed ACP session after unconfirmed prompt cancellation",
			fields...,
		)
		return clearErr
	}
	a.retireSessionProcess(session.process, errors.Join(reason, closeErr))
	return errors.Join(
		reason,
		closeErr,
		a.clearPromptSessionState(ctx, invocation, session),
	)
}

func (a *ACPAgent) retireUnconfirmedPrompt(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	reason error,
) error {
	a.retireSessionProcess(session.process, reason)
	return errors.Join(reason, a.clearPromptSessionState(ctx, invocation, session))
}

func (a *ACPAgent) clearPromptSessionState(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
) error {
	if invocation == nil || invocation.Session == nil || invocation.SessionService == nil {
		return nil
	}
	clearCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		defaultPromptCancelTimeout,
	)
	defer cancel()
	unlock := a.sessions.lockState(session.key)
	defer unlock()
	if current := a.sessions.lookup(session.key); current != nil && current != session {
		return nil
	}
	return a.clearPersistedSessionID(clearCtx, invocation)
}

func promptRPCContext(
	ctx context.Context,
	process *processConnection,
) (context.Context, context.CancelFunc) {
	rpcCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if process == nil || process.ctx == nil {
		return rpcCtx, cancel
	}
	stop := context.AfterFunc(process.ctx, cancel)
	return rpcCtx, func() {
		stop()
		cancel()
	}
}

func promptContextError(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func watchPromptDelivery(
	deliveryCtx context.Context,
	turn *activeTurn,
	processCtx context.Context,
	promptDone <-chan struct{},
	cancel context.CancelFunc,
) <-chan struct{} {
	done := make(chan struct{})
	var processDone <-chan struct{}
	if processCtx != nil {
		processDone = processCtx.Done()
	}
	go func() {
		defer close(done)
		select {
		case <-deliveryCtx.Done():
			return
		case <-turn.overflowed():
			cancel()
			return
		case <-processDone:
			cancel()
			return
		case <-promptDone:
		}

		timer := time.NewTimer(defaultPromptDeliveryStop)
		defer timer.Stop()
		select {
		case <-deliveryCtx.Done():
			return
		case <-turn.overflowed():
			cancel()
		case <-processDone:
			cancel()
		case <-timer.C:
			cancel()
		}
	}()
	return done
}

func promptSignalClosed(signal <-chan struct{}) bool {
	select {
	case <-signal:
		return true
	default:
		return false
	}
}

func (a *ACPAgent) emitEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	out chan<- *event.Event,
	evt *event.Event,
) error {
	if evt == nil {
		return nil
	}
	statePending := session.applyStateDelta(evt)
	err := agent.EmitEvent(ctx, invocation, out, evt)
	if err == nil && statePending {
		session.markStateDeltaDelivered()
	}
	if err != nil {
		fields := acpSessionLogFields(session)
		if invocation != nil {
			fields = append(fields, "invocation_id", invocation.InvocationID)
		}
		warnContext(ctx, "acpagent: emit event failed", append(fields, "error", err)...)
	}
	return err
}

func (a *ACPAgent) emitTerminalError(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	out chan<- *event.Event,
	err error,
) {
	if err == nil {
		err = errors.New("acpagent: prompt failed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fields := acpSessionLogFields(session)
	if invocation != nil {
		fields = append(fields, "invocation_id", invocation.InvocationID)
	}
	fields = append(fields, "error", err)
	switch {
	case errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, errSessionUpdateOverflow):
		warnContext(ctx, "acpagent: prompt stopped", fields...)
	default:
		errorContext(ctx, "acpagent: prompt failed", fields...)
	}
	evt := event.NewErrorEvent(
		invocation.InvocationID,
		a.config.Name,
		model.ErrorTypeRunError,
		err.Error(),
	)
	terminalCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		defaultTerminalEventTimeout,
	)
	defer cancel()
	_ = a.emitEvent(terminalCtx, invocation, session, out, evt)
}
