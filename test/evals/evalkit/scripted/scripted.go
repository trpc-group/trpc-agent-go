//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package scripted provides a deterministic model.Model implementation for
// contract-layer evaluation cases. Every GenerateContent call consumes exactly
// one Step, so a case can express the model side of a scenario without a live
// provider.
package scripted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/internal/jsonmap"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/statecopy"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// ErrExhausted is returned when the script has fewer steps than the framework
// requested calls. It is a script bug, not a framework bug.
var ErrExhausted = errors.New("scripted model: script exhausted")

// Frame is one streamed response frame.
type Frame struct {
	Content   string
	ToolCalls []model.ToolCall
	Partial   bool
	Done      bool
	Error     *model.ResponseError
	Usage     *model.Usage
}

// Step is one scripted model call.
type Step struct {
	// Before runs synchronously before the channel is returned. Returning an
	// error fails the model call at the system level.
	Before func(ctx context.Context, req *model.Request) error
	// Gate blocks the first frame until the channel is closed or the context
	// is done. It is the synchronization primitive for overlap and ordering
	// assertions.
	Gate <-chan struct{}
	// SystemErr makes GenerateContent return an error immediately.
	SystemErr error
	// Frames are emitted in order after Gate opens.
	Frames []Frame
	// Handler builds the frames from the actual request. It runs after Gate
	// opens, so a case can echo request content or fail conditionally.
	Handler func(ctx context.Context, req *model.Request) ([]Frame, error)
}

// Model is a deterministic model backed by an ordered script.
type Model struct {
	name string

	mu       sync.Mutex
	steps    []Step
	next     int
	requests []*model.Request
	seq      int
}

// New creates a scripted model.
func New(name string, steps ...Step) *Model {
	return &Model{name: name, steps: steps}
}

// Info implements model.Model.
func (m *Model) Info() model.Info {
	return model.Info{Name: m.name}
}

// Add appends steps to the script.
func (m *Model) Add(steps ...Step) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps = append(m.steps, steps...)
}

// Requests returns independent snapshots of the requests received so far, in
// call order. Each snapshot has its own tools map but shares the live tool
// implementations.
func (m *Model) Requests() []*model.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*model.Request, len(m.requests))
	for i, req := range m.requests {
		out[i] = cloneRequest(req)
	}
	return out
}

// RequestCount returns how many model calls were received.
func (m *Model) RequestCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

// Remaining returns how many steps are still unused.
func (m *Model) Remaining() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.steps) - m.next
}

// GenerateContent implements model.Model.
func (m *Model) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("scripted model: nil request")
	}
	m.mu.Lock()
	m.requests = append(m.requests, cloneRequest(req))
	callIndex := len(m.requests)
	if m.next >= len(m.steps) {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: call %d", ErrExhausted, callIndex)
	}
	step := m.steps[m.next]
	m.next++
	m.mu.Unlock()

	if step.Before != nil {
		if err := step.Before(ctx, req); err != nil {
			return nil, err
		}
	}
	if step.SystemErr != nil {
		return nil, step.SystemErr
	}

	ch := make(chan *model.Response, len(step.Frames)+1)
	go func() {
		defer close(ch)
		if step.Gate != nil {
			select {
			case <-step.Gate:
			case <-ctx.Done():
				return
			}
		}
		frames := step.Frames
		if step.Handler != nil {
			built, err := step.respond(ctx, req)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				built = []Frame{{
					Done: true,
					Error: &model.ResponseError{
						Type:    model.ErrorTypeFlowError,
						Message: err.Error(),
					},
				}}
			}
			frames = built
		}
		for _, frame := range frames {
			select {
			case <-ctx.Done():
				return
			case ch <- m.response(frame):
			}
		}
	}()
	return ch, nil
}

// respond runs on the response goroutine, outside the trial's panic handler.
func (s Step) respond(ctx context.Context, req *model.Request) (frames []Frame, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("scripted model: response handler panic: %v", recovered)
		}
	}()
	return s.Handler(ctx, req)
}

func (m *Model) response(frame Frame) *model.Response {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("%s-resp-%d", m.name, m.seq)
	m.mu.Unlock()

	rsp := &model.Response{
		ID:        id,
		Object:    model.ObjectTypeChatCompletion,
		Created:   time.Now().Unix(),
		Model:     m.name,
		Done:      frame.Done,
		IsPartial: frame.Partial,
		Error:     frame.Error,
	}
	if frame.Usage != nil {
		// The framework attaches timing metadata to the response usage. Sharing
		// one Usage pointer across frames or steps would create a data race.
		usage := *frame.Usage
		rsp.Usage = &usage
	}
	choice := model.Choice{Index: 0}
	if frame.Partial {
		choice.Delta = model.Message{
			Role:      model.RoleAssistant,
			Content:   frame.Content,
			ToolCalls: frame.ToolCalls,
		}
	} else {
		choice.Message = model.Message{
			Role:      model.RoleAssistant,
			Content:   frame.Content,
			ToolCalls: frame.ToolCalls,
		}
	}
	rsp.Choices = []model.Choice{choice}
	return rsp
}

var defaultUsage = &model.Usage{
	PromptTokens:     20,
	CompletionTokens: 10,
	TotalTokens:      30,
}

// Text streams each delta as a partial frame and finishes with one complete
// non-partial frame carrying the joined text. A single delta emits one complete
// frame (matching Reply).
func Text(deltas ...string) Step {
	if len(deltas) == 0 {
		return Step{Frames: []Frame{{Done: true, Usage: defaultUsage}}}
	}
	if len(deltas) == 1 {
		return Step{Frames: []Frame{{Content: deltas[0], Partial: false, Done: true, Usage: defaultUsage}}}
	}
	frames := make([]Frame, 0, len(deltas)+1)
	var joined string
	for _, delta := range deltas {
		joined += delta
		frames = append(frames, Frame{Content: delta, Partial: true, Done: false})
	}
	frames = append(frames, Frame{Content: joined, Partial: false, Done: true, Usage: defaultUsage})
	return Step{Frames: frames}
}

// StreamToolCall emits argument chunks as partial delta frames followed by one
// complete non-partial tool-call frame with the concatenated arguments.
func StreamToolCall(id, name string, argChunks ...string) Step {
	frames := make([]Frame, 0, len(argChunks)+1)
	var joined string
	for i, chunk := range argChunks {
		joined += chunk
		tc := model.ToolCall{
			Type: "function",
			Function: model.FunctionDefinitionParam{
				Arguments: []byte(chunk),
			},
		}
		if i == 0 {
			tc.ID = id
			tc.Function.Name = name
		}
		frames = append(frames, Frame{
			ToolCalls: []model.ToolCall{tc},
			Partial:   true,
			Done:      false,
		})
	}
	if joined == "" {
		joined = "{}"
	}
	frames = append(frames, Frame{
		ToolCalls: []model.ToolCall{{
			ID:   id,
			Type: "function",
			Function: model.FunctionDefinitionParam{
				Name:      name,
				Arguments: []byte(joined),
			},
		}},
		Partial: false,
		Done:    false,
		Usage:   defaultUsage,
	})
	return Step{Frames: frames}
}

// MidStreamError emits one partial text frame and then a terminal API error
// frame. Use it to verify failover does not replay after the first frame.
func MidStreamError(partialText, errorType, message string) Step {
	return Step{Frames: []Frame{
		{Content: partialText, Partial: true, Done: false},
		{
			Done: true,
			Error: &model.ResponseError{
				Type:    errorType,
				Message: message,
			},
		},
	}}
}

// Reply is a single-frame text reply.
func Reply(text string) Step { return Text(text) }

// ToolCallSpec declares one tool call in a scripted model step.
type ToolCallSpec struct {
	ID   string
	Name string
	Args any
}

// ToolCalls emits one assistant message carrying the given tool calls. The
// response is not done: the framework is expected to execute the tools.
func ToolCalls(calls ...ToolCallSpec) Step {
	if len(calls) == 0 {
		return Reply("")
	}
	modelCalls := make([]model.ToolCall, 0, len(calls))
	for _, call := range calls {
		modelCalls = append(modelCalls, model.ToolCall{
			ID:   call.ID,
			Type: "function",
			Function: model.FunctionDefinitionParam{
				Name:      call.Name,
				Arguments: mustJSON(call.Args),
			},
		})
	}
	return Step{Frames: []Frame{{ToolCalls: modelCalls, Done: false, Usage: defaultUsage}}}
}

// ToolCall emits a single tool call.
func ToolCall(id, name string, args any) Step {
	return ToolCalls(ToolCallSpec{ID: id, Name: name, Args: args})
}

// APIError emits an API-level error response. The framework must surface it as
// an error event instead of crashing.
func APIError(errorType, message string) Step {
	return Step{Frames: []Frame{{
		Done: true,
		Error: &model.ResponseError{
			Type:    errorType,
			Message: message,
		},
		Usage: defaultUsage,
	}}}
}

// Respond builds the response from the actual request. Use it to echo request
// content or to fail conditionally without a live model.
func Respond(handler func(ctx context.Context, req *model.Request) ([]Frame, error)) Step {
	return Step{Handler: handler}
}

// SystemError fails the model call at the function level.
func SystemError(err error) Step {
	return Step{SystemErr: err}
}

// Blocked waits for gate before emitting the wrapped step.
func Blocked(gate <-chan struct{}, step Step) Step {
	step.Gate = gate
	return step
}

// Gate returns a channel and a close function for building synchronization
// points.
func Gate() (<-chan struct{}, func()) {
	ch := make(chan struct{})
	var once sync.Once
	return ch, func() { once.Do(func() { close(ch) }) }
}

func mustJSON(v any) []byte {
	if v == nil {
		return []byte("{}")
	}
	if raw, ok := v.([]byte); ok {
		return raw
	}
	if raw, ok := v.(string); ok {
		return []byte(raw)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return []byte(fmt.Sprintf(`{"__marshal_error":%q}`, err.Error()))
	}
	return data
}

func cloneRequest(req *model.Request) *model.Request {
	clone := *req
	clone.Messages = slices.Clone(req.Messages)
	for i, msg := range req.Messages {
		if msg.ProviderData != nil {
			clone.Messages[i] = providerdata.CloneMessage(msg)
		} else {
			clone.Messages[i] = statecopy.Message(msg)
		}
	}
	clone.StructuredOutput = clonePtr(req.StructuredOutput)
	if out := clone.StructuredOutput; out != nil && out.JSONSchema != nil {
		out.JSONSchema = clonePtr(out.JSONSchema)
		out.JSONSchema.Schema = jsonmap.Clone(out.JSONSchema.Schema)
	}
	clone.Headers = maps.Clone(req.Headers)
	clone.Tools = maps.Clone(req.Tools)
	clone.ExtraFields = jsonmap.Clone(req.ExtraFields)
	clone.Stop = slices.Clone(req.Stop)
	clone.MaxTokens = clonePtr(req.MaxTokens)
	clone.Temperature = clonePtr(req.Temperature)
	clone.TopP = clonePtr(req.TopP)
	clone.PresencePenalty = clonePtr(req.PresencePenalty)
	clone.FrequencyPenalty = clonePtr(req.FrequencyPenalty)
	clone.Logprobs = clonePtr(req.Logprobs)
	clone.TopLogprobs = clonePtr(req.TopLogprobs)
	clone.ReasoningEffort = clonePtr(req.ReasoningEffort)
	clone.ThinkingEnabled = clonePtr(req.ThinkingEnabled)
	clone.ThinkingTokens = clonePtr(req.ThinkingTokens)
	clone.ThinkingLevel = clonePtr(req.ThinkingLevel)
	return &clone
}

func clonePtr[T any](v *T) *T {
	if v == nil {
		return nil
	}
	value := *v
	return &value
}
