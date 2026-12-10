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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-a2a-go/v2/client"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	protocolserver "trpc.group/trpc-go/trpc-a2a-go/v2/server"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	ia2a "trpc.group/trpc-go/trpc-agent-go/internal/a2a"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestCallCompletionCallback(t *testing.T) {
	message := protocol.NewMessage(protocol.MessageRoleAgent, []*protocol.Part{protocol.NewTextPart("hello")})
	failedMessage := message
	failedMessage.Metadata = map[string]any{
		ia2a.MessageMetadataErrorTypeKey:    "remote_error",
		ia2a.MessageMetadataErrorMessageKey: "backend failed",
	}
	unaryTask := func(state protocol.TaskState) *protocol.SendMessageResponse {
		task := protocol.NewTask("task", "context")
		task.Status.State = state
		return protocol.NewSendMessageResponseTask(task)
	}
	streamStatus := func(state protocol.TaskState) protocol.StreamResponse {
		return protocol.NewStreamResponseStatusUpdate(&protocol.TaskStatusUpdateEvent{
			TaskID: "task", ContextID: "context", Status: protocol.TaskStatus{State: state},
		})
	}
	for _, tc := range []struct {
		name      string
		binding   string
		streaming bool
		status    int
		response  any
		frames    []protocol.StreamResponse
		wantState protocol.TaskState
		wantErr   bool
		wantCause error
	}{
		{name: "unary message", status: 200, response: protocol.NewSendMessageResponseMessage(&message)},
		{name: "unary pending", status: 200, response: unaryTask(protocol.TaskStateSubmitted), wantState: protocol.TaskStateSubmitted},
		{name: "unary failed", status: 200, response: unaryTask(protocol.TaskStateFailed), wantState: protocol.TaskStateFailed, wantErr: true},
		{name: "unary structured error", status: 200, response: protocol.NewSendMessageResponseMessage(&failedMessage), wantErr: true},
		{name: "unary HTTP error", status: 429, wantErr: true},
		{
			name: "HTTP JSON completed stream", binding: protocol.ProtocolBindingHTTPJSON, streaming: true, status: 200,
			frames: []protocol.StreamResponse{
				streamStatus(protocol.TaskStateWorking), streamStatus(protocol.TaskStateCompleted),
			},
			wantState: protocol.TaskStateCompleted,
		},
		{
			name: "streaming direct message", streaming: true, status: 200,
			frames: []protocol.StreamResponse{protocol.NewStreamResponseMessage(&message)},
		},
		{
			name: "streaming structured error", streaming: true, status: 200,
			frames: []protocol.StreamResponse{protocol.NewStreamResponseMessage(&failedMessage)}, wantErr: true,
		},
		{
			name: "streaming input required", streaming: true, status: 200,
			frames: []protocol.StreamResponse{streamStatus(protocol.TaskStateInputRequired)}, wantState: protocol.TaskStateInputRequired,
		},
		{
			name: "streaming auth required", streaming: true, status: 200,
			frames: []protocol.StreamResponse{streamStatus(protocol.TaskStateAuthRequired)}, wantState: protocol.TaskStateAuthRequired,
		},
		{
			name: "streaming rejected", streaming: true, status: 200,
			frames: []protocol.StreamResponse{streamStatus(protocol.TaskStateRejected)}, wantState: protocol.TaskStateRejected, wantErr: true,
		},
		{
			name: "incomplete stream", streaming: true, status: 200,
			frames:    []protocol.StreamResponse{streamStatus(protocol.TaskStateWorking)},
			wantState: protocol.TaskStateWorking, wantErr: true, wantCause: io.ErrUnexpectedEOF,
		},
		{name: "empty stream", streaming: true, status: 200, wantErr: true, wantCause: io.ErrUnexpectedEOF},
		{name: "streaming HTTP error", streaming: true, status: 503, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.streaming {
					w.Header().Set("Content-Type", protocol.MediaTypeEventStream)
				} else {
					w.Header().Set("Content-Type", protocol.MediaTypeJSON)
				}
				w.WriteHeader(tc.status)
				if tc.streaming {
					for _, frame := range tc.frames {
						data, err := json.Marshal(frame)
						if err != nil {
							t.Error(err)
							return
						}
						fmt.Fprintf(w, "data: %s\n\n", data)
					}
				} else if tc.response != nil {
					if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "result": tc.response}); err != nil {
						t.Error(err)
					}
				}
			}))
			defer server.Close()
			if tc.binding == "" {
				tc.binding = protocol.ProtocolBindingJSONRPC
			}
			var completions []CallCompletion
			remote := newObservedAgent(t, server.URL, tc.streaming, &completions,
				WithA2AClientExtraOptions(client.WithProtocolBinding(tc.binding)))
			started := time.Now()
			drainObservedAgent(t, context.Background(), remote)
			got := onlyCompletion(t, completions)
			wantMethod := protocol.MethodMessageSend
			if tc.streaming {
				wantMethod = protocol.MethodMessageStream
			}
			if got.Method != wantMethod || got.HTTPStatus != tc.status || got.TaskState != tc.wantState {
				t.Errorf("completion = %+v, want method %s, HTTP %d, task state %s", got, wantMethod, tc.status, tc.wantState)
			}
			if (got.Err != nil) != tc.wantErr || (tc.wantCause != nil && !errors.Is(got.Err, tc.wantCause)) {
				t.Errorf("completion error = %v, want error %v (cause %v)", got.Err, tc.wantErr, tc.wantCause)
			}
			if got.Duration <= 0 || got.CompletedAt.Before(started) || got.CompletedAt.After(time.Now()) {
				t.Errorf("completion time = %v, duration = %v", got.CompletedAt, got.Duration)
			}
		})
	}
}

func TestCallCompletionContextEnd(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(fmt.Sprintf("streaming=%v/%s", streaming, want), func(t *testing.T) {
				started := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if streaming {
						w.Header().Set("Content-Type", protocol.MediaTypeEventStream)
						w.(http.Flusher).Flush()
					}
					close(started)
					<-r.Context().Done()
				}))
				defer server.Close()

				var completions []CallCompletion
				observed := make(chan struct{})
				remote := newObservedAgent(t, server.URL, streaming, &completions,
					WithCallCompletionCallback(func(_ context.Context, result CallCompletion) {
						completions = append(completions, result)
						close(observed)
					}))
				timeout := 3 * time.Second
				if want == context.DeadlineExceeded {
					timeout = 250 * time.Millisecond
				}
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				if want == context.Canceled {
					go func() {
						select {
						case <-started:
							cancel()
						case <-ctx.Done():
						}
					}()
				}
				drainObservedAgent(t, ctx, remote)
				select {
				case <-observed:
				case <-time.After(3 * time.Second):
					t.Fatal("completion callback was not called")
				}
				got := onlyCompletion(t, completions)
				if !errors.Is(got.Err, want) {
					t.Errorf("completion error = %v, want %v", got.Err, want)
				}
			})
		}
	}
}

func TestCallCompletionHTTPClientTimeoutAfterHeaders(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%v", streaming), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				contentType := protocol.MediaTypeJSON
				if streaming {
					contentType = protocol.MediaTypeEventStream
				}
				w.Header().Set("Content-Type", contentType)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			var completions []CallCompletion
			remote := newObservedAgent(t, server.URL, streaming, &completions,
				WithA2AClientExtraOptions(client.WithTimeout(250*time.Millisecond)))
			drainObservedAgent(t, context.Background(), remote)
			got := onlyCompletion(t, completions)
			if got.HTTPStatus != http.StatusOK || !errors.Is(got.Err, context.DeadlineExceeded) {
				t.Fatalf("completion = %+v, want HTTP 200 and a deadline error", got)
			}
		})
	}
}

func TestCallCompletionIsolatesConcurrentRuns(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("X-Test-Call") == "reject" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", protocol.MediaTypeJSON)
		message := protocol.NewMessage(protocol.MessageRoleAgent, []*protocol.Part{protocol.NewTextPart("ok")})
		if err := json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "result": protocol.NewSendMessageResponseMessage(&message),
		}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	completions := make(chan CallCompletion, 4)
	remote, err := New(
		WithAgentCard(&protocolserver.AgentCard{Name: "remote", URL: server.URL}),
		WithCallCompletionCallback(func(_ context.Context, result CallCompletion) {
			completions <- result
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	slowEvents, err := remote.Run(ctx, &agent.Invocation{
		InvocationID: "slow", Message: model.NewUserMessage("hello"),
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the first invocation did not reach the server")
	}
	rejected := &agent.Invocation{InvocationID: "rejected", Message: model.NewUserMessage("hello")}
	agent.WithA2ARequestOptions(client.WithRequestHeader("X-Test-Call", "reject"))(&rejected.RunOptions)
	rejectedEvents, err := remote.Run(ctx, rejected)
	if err != nil {
		t.Fatal(err)
	}
	drainCompletionEvents(t, rejectedEvents)
	close(release)
	drainCompletionEvents(t, slowEvents)

	if len(completions) != 2 {
		t.Fatalf("got %d callbacks, want 2", len(completions))
	}
	if rejected := <-completions; rejected.HTTPStatus != http.StatusTooManyRequests || rejected.Err == nil {
		t.Errorf("rejected completion = %+v", rejected)
	}
	if success := <-completions; success.HTTPStatus != http.StatusOK || success.Err != nil {
		t.Errorf("successful completion = %+v", success)
	}
}

func TestCallCompletionSkipsBuildFailure(t *testing.T) {
	var completions []CallCompletion
	remote := newObservedAgent(t, "http://unused", false, &completions,
		WithBuildMessageHook(func(ConvertToA2AMessageFunc) ConvertToA2AMessageFunc {
			return func(string, *agent.Invocation) (*protocol.Message, error) {
				return nil, errors.New("message build failed")
			}
		}))
	drainObservedAgent(t, context.Background(), remote)
	if len(completions) != 0 {
		t.Fatalf("completions = %+v, want none", completions)
	}
}

type completionHTTPHandler func(context.Context, *http.Client, *http.Request) (*http.Response, error)

func (h completionHTTPHandler) Handle(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
	return h(ctx, c, req)
}

func TestCallCompletionWithCustomHTTPHandler(t *testing.T) {
	want := errors.New("custom handler error")
	handler := completionHTTPHandler(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return nil, want
	})
	var completions []CallCompletion
	remote := newObservedAgent(t, "http://unused", false, &completions,
		WithA2AClientExtraOptions(client.WithHTTPReqHandler(handler)))
	drainObservedAgent(t, context.Background(), remote)
	got := onlyCompletion(t, completions)
	if got.HTTPStatus != 0 || !errors.Is(got.Err, want) {
		t.Fatalf("completion = %+v, want no HTTP status and %v", got, want)
	}
}

func TestCallCompletionRecoversCallbackPanic(t *testing.T) {
	var completions []CallCompletion
	handler := completionHTTPHandler(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return nil, errors.New("request failed")
	})
	remote := newObservedAgent(t, "http://unused", false, &completions,
		WithA2AClientExtraOptions(client.WithHTTPReqHandler(handler)),
		WithCallCompletionCallback(func(context.Context, CallCompletion) {
			panic("observer panic")
		}))
	drainObservedAgent(t, context.Background(), remote)
}

func newObservedAgent(t *testing.T, url string, streaming bool, completions *[]CallCompletion, options ...Option) *A2AAgent {
	t.Helper()
	opts := []Option{
		WithAgentCard(&protocolserver.AgentCard{Name: "remote", URL: url}),
		WithEnableStreaming(streaming),
		WithCallCompletionCallback(func(_ context.Context, result CallCompletion) {
			*completions = append(*completions, result)
		}),
	}
	remote, err := New(append(opts, options...)...)
	if err != nil {
		t.Fatal(err)
	}
	return remote
}

func drainObservedAgent(t *testing.T, ctx context.Context, remote *A2AAgent) {
	t.Helper()
	events, err := remote.Run(ctx, &agent.Invocation{
		InvocationID: "invocation", Message: model.NewUserMessage("hello"),
	})
	if err != nil {
		t.Fatal(err)
	}
	drainCompletionEvents(t, events)
}

func drainCompletionEvents(t *testing.T, events <-chan *event.Event) {
	t.Helper()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return
			}
		case <-timer.C:
			t.Fatal("agent did not finish")
		}
	}
}

func onlyCompletion(t *testing.T, completions []CallCompletion) CallCompletion {
	t.Helper()
	if len(completions) != 1 {
		t.Fatalf("completions = %+v, want exactly one", completions)
	}
	return completions[0]
}
