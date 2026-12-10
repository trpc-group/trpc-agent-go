//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package a2aagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	"trpc.group/trpc-go/trpc-agent-go/event"
	ia2a "trpc.group/trpc-go/trpc-agent-go/internal/a2a"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// CallCompletion describes one outbound A2A message call made by an A2AAgent.
type CallCompletion struct {
	// Method is protocol.MethodMessageSend or protocol.MethodMessageStream.
	Method string
	// CompletedAt is the local time at which the agent determined the call result.
	CompletedAt time.Time
	// Duration is the elapsed time from starting the call to CompletedAt.
	Duration time.Duration
	// HTTPStatus is the observed response status. It is zero if there was no
	// response or a custom A2A client HTTP request handler was configured.
	HTTPStatus int
	// TaskState is the last observed A2A task state, preferring a state that
	// ended the current turn. It is empty for a direct message or when no
	// task state was received.
	TaskState protocol.TaskState
	// Err is a request, stream, or response processing error. A nil Err with
	// a TaskState still requires interpreting that state to determine the outcome.
	Err error
}

// WithCallCompletionCallback installs an observer for completed SendMessage and
// SendStreamingMessage calls. The callback runs once on the invocation goroutine
// before it closes its event channel, including when a started call is canceled.
// Agent Card discovery and failures during message construction are excluded.
// A callback must return promptly and support concurrent invocations. Its context
// can already be canceled. A nil callback disables observation.
func WithCallCompletionCallback(callback func(context.Context, CallCompletion)) Option {
	return func(a *A2AAgent) {
		a.callCompletionCallback = callback
	}
}

type callObservation struct {
	CallCompletion
	startedAt time.Time
	body      *observedResponseBody
}

type callObservationKey struct{}

func (r *A2AAgent) observeCall(ctx context.Context, method string) (context.Context, *callObservation) {
	if r.callCompletionCallback == nil {
		return ctx, nil
	}
	call := &callObservation{
		CallCompletion: CallCompletion{Method: method},
		startedAt:      time.Now(),
	}
	return context.WithValue(ctx, callObservationKey{}, call), call
}

func (r *A2AAgent) completeCall(ctx context.Context, call *callObservation) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.ErrorfContext(ctx, "%s A2A call completion callback panicked: %v", log.PanicPrefix, recovered)
		}
	}()
	r.callCompletionCallback(ctx, call.CallCompletion)
}

func (c *callObservation) finish(err error) {
	c.Err = err
	c.CompletedAt = time.Now()
	c.Duration = c.CompletedAt.Sub(c.startedAt)
}

func (c *callObservation) finishRequestError(err error) {
	if readErr := c.body.err(); readErr != nil && !errors.Is(err, readErr) {
		err = errors.Join(err, readErr)
	}
	c.finish(err)
}

type observingHTTPHandler struct{}

func (observingHTTPHandler) Handle(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
	if c == nil {
		return nil, fmt.Errorf("a2aClient.httpRequestHandler: http client is nil")
	}
	resp, err := c.Do(req) // #nosec G704 -- The underlying A2A client constructs requests for the configured endpoint.
	if err != nil {
		return nil, fmt.Errorf("a2aClient.httpRequestHandler: http request failed: %w", err)
	}
	if call, ok := ctx.Value(callObservationKey{}).(*callObservation); ok {
		call.HTTPStatus = resp.StatusCode
		if resp.Body != nil {
			call.body = &observedResponseBody{ReadCloser: resp.Body}
			resp.Body = call.body
		}
	}
	return resp, nil
}

type observedResponseBody struct {
	io.ReadCloser
	mu      sync.Mutex
	readErr error
}

func (b *observedResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.mu.Lock()
		b.readErr = err
		b.mu.Unlock()
	}
	return n, err
}

func (b *observedResponseBody) err() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.readErr
}

func callResponseError(response any, events []*event.Event) error {
	for _, evt := range events {
		if err := snapshotResponseError(evt); err != nil {
			return err
		}
	}
	if err := protocolResponseError(response); err != nil {
		return err
	}
	return nil
}

func protocolResponseError(response any) *model.ResponseError {
	parse := func(metadata map[string]any) *model.ResponseError {
		return ia2a.ResponseErrorFromMetadata(metadata, "", model.ErrorTypeFlowError)
	}
	switch value := response.(type) {
	case *protocol.Message:
		if value != nil {
			return parse(value.Metadata)
		}
	case *protocol.Task:
		if value != nil {
			return taskProtocolError(value.Status, value.Metadata)
		}
	case *protocol.TaskStatusUpdateEvent:
		if value != nil {
			return taskProtocolError(value.Status, value.Metadata)
		}
	case *protocol.TaskArtifactUpdateEvent:
		if value != nil {
			if err := parse(value.Artifact.Metadata); err != nil {
				return err
			}
			return parse(value.Metadata)
		}
	}
	return nil
}

func taskProtocolError(status protocol.TaskStatus, metadata map[string]any) *model.ResponseError {
	if status.Message != nil {
		metadata = mergeTaskMetadata("", status.Message.Metadata, metadata)
	}
	return taskResponseError(&parseResult{
		taskState:     status.State,
		responseError: ia2a.ResponseErrorFromMetadata(metadata, "", model.ErrorTypeFlowError),
	})
}

func snapshotResponseError(evt *event.Event) *model.ResponseError {
	if evt == nil || evt.Response == nil || evt.Response.Error == nil {
		return nil
	}
	err := *evt.Response.Error
	if err.Param != nil {
		param := *err.Param
		err.Param = &param
	}
	if err.Code != nil {
		code := *err.Code
		err.Code = &code
	}
	return &err
}

func (r streamingEventResult) completionError(ctx context.Context, body *observedResponseBody) error {
	if r.callErr != nil {
		return r.callErr
	}
	if r.sawTaskEnd {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The underlying A2A client closes the event channel on transport read errors.
	if err := body.err(); err != nil {
		return err
	}
	if !r.sawTask && r.sawMessage {
		return nil
	}
	return io.ErrUnexpectedEOF
}
