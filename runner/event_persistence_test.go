//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type persistReliabilityModel struct {
	name     string
	calls    atomic.Int32
	generate func(ctx context.Context, call int, req *model.Request) (<-chan *model.Response, error)
}

func (m *persistReliabilityModel) Info() model.Info { return model.Info{Name: m.name} }

func (m *persistReliabilityModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	return m.generate(ctx, int(m.calls.Add(1)), req)
}

type persistReliabilityPlugin struct {
	name string
	fn   func(context.Context, *agent.Invocation, *event.Event) (*event.Event, error)
}

func (p *persistReliabilityPlugin) Name() string { return p.name }

func (p *persistReliabilityPlugin) Register(r *plugin.Registry) {
	r.OnEvent(p.fn)
}

// ctxCheckingSessionService wraps a SessionService and rejects AppendEvent when
// ctx is already expired, matching network-backed stores (Postgres/MySQL/Redis).
type ctxCheckingSessionService struct {
	session.Service
	onAppend func(ctx context.Context, sess *session.Session, evt *event.Event, next func() error) error
}

func (s *ctxCheckingSessionService) AppendEvent(
	ctx context.Context,
	sess *session.Session,
	evt *event.Event,
	opts ...session.Option,
) error {
	next := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.Service.AppendEvent(ctx, sess, evt, opts...)
	}
	if s.onAppend != nil {
		return s.onAppend(ctx, sess, evt, next)
	}
	return next()
}

func TestRunner_SlowClientQueuedToolResultPersistsOnceAtDeadline(t *testing.T) {
	toolDone := make(chan struct{})
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		defer close(toolDone)
		return "secret-tool-output", nil
	}, function.WithName("work"))

	mdl := &persistReliabilityModel{
		name: "slow-client-dl",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 4)
			if call == 1 {
				// Emit two partial chunks plus the tool-call response with buffer=2:
				// partials fill processedEventCh (2/2), so Runner pops the tool-call
				// event (freeing agentEventCh so Flow executes work and queues the
				// tool result) and then stalls forwarding the tool-call event to the
				// unread processedEventCh until runCtx expires.
				ch <- &model.Response{
					ID:        "r1",
					Object:    model.ObjectTypeChatCompletionChunk,
					IsPartial: true,
					Choices:   []model.Choice{{Delta: model.NewAssistantMessage("thinking-1")}},
				}
				ch <- &model.Response{
					ID:        "r1",
					Object:    model.ObjectTypeChatCompletionChunk,
					IsPartial: true,
					Choices:   []model.Choice{{Delta: model.NewAssistantMessage("thinking-2")}},
				}
				msg := model.NewAssistantMessage("")
				msg.ToolCalls = []model.ToolCall{{
					ID:       "call-1",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
				}}
				ch <- &model.Response{
					ID:      "r1",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: msg}},
				}
			} else {
				ch <- &model.Response{
					ID:      "r2",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage("final")}},
				}
			}
			close(ch)
			return ch, nil
		},
	}

	var (
		pluginCalls atomic.Int32
		appendCalls atomic.Int32
		mu          sync.Mutex
		savedBody   string
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			err := next()
			if err == nil && evt != nil && evt.IsToolResultResponse() {
				appendCalls.Add(1)
				mu.Lock()
				savedBody = evt.Choices[0].Message.Content
				mu.Unlock()
			}
			return err
		},
	}
	plug := &persistReliabilityPlugin{
		name: "redact",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				e.Choices[0].Message.Content = "[redacted]"
			}
			return e, nil
		},
	}

	ag := llmagent.New(
		"agent",
		llmagent.WithModel(mdl),
		llmagent.WithTools([]tool.Tool{work}),
		llmagent.WithChannelBufferSize(2),
	)
	r := NewRunner("app-slow-dl", ag, WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	runCtx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)

	// Wait until the tool finishes while NEVER reading ch, so Runner stalls on
	// processedEventCh and the tool result stays queued until runCtx expires.
	<-toolDone
	<-runCtx.Done()
	for range ch {
	}

	require.Eventually(t, func() bool {
		return appendCalls.Load() == 1
	}, 3*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, pluginCalls.Load(), "OnEvent must run exactly once")
	require.EqualValues(t, 1, appendCalls.Load(), "tool result must be persisted exactly once")
	mu.Lock()
	require.Equal(t, "[redacted]", savedBody)
	mu.Unlock()
}

func TestRunner_InFlightOnEventReusesSnapshotAndRewrittenIDAtDeadline(t *testing.T) {
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		return "raw-sensitive", nil
	}, function.WithName("work"))

	mdl := &persistReliabilityModel{
		name: "inflight-plugin-dl",
		generate: func(_ context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			msg := model.NewAssistantMessage("")
			msg.ToolCalls = []model.ToolCall{{
				ID:       "call-1",
				Type:     "function",
				Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
			}}
			ch <- &model.Response{
				ID:      "r1",
				Object:  model.ObjectTypeChatCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: msg}},
			}
			close(ch)
			return ch, nil
		},
	}

	runCtx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()

	var (
		pluginCalls atomic.Int32
		appendCalls atomic.Int32
		mu          sync.Mutex
		savedEvent  *event.Event
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			if evt != nil && evt.IsToolResultResponse() {
				appendCalls.Add(1)
			}
			if err := next(); err != nil {
				return err
			}
			if evt != nil && evt.IsToolResultResponse() {
				mu.Lock()
				savedEvent = cloneEventPreservingID(evt)
				mu.Unlock()
			}
			return nil
		},
	}
	plug := &persistReliabilityPlugin{
		name: "slow-redact-rewrite-id",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				// Stall until runCtx expires so fallback waits on single-flight OnEvent.
				<-runCtx.Done()
				e.ID = "public-rewritten-id"
				e.Choices[0].Message.Content = "masked-by-single-flight"
			}
			return e, nil
		},
	}

	ag := llmagent.New("agent", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}))
	r := NewRunner("app-inflight-plugin", ag, WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return savedEvent != nil
	}, 3*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, pluginCalls.Load(), "in-flight OnEvent must execute only once")
	require.EqualValues(t, 1, appendCalls.Load(), "AppendEvent must execute only once with live fallback ctx")
	mu.Lock()
	require.Equal(t, "public-rewritten-id", savedEvent.ID)
	require.Equal(t, "masked-by-single-flight", savedEvent.Choices[0].Message.Content)
	mu.Unlock()
}

func TestRunner_ConcurrentAppendAndFallbackIsAtMostOnce(t *testing.T) {
	for _, failStorage := range []bool{false, true} {
		failStorage := failStorage
		t.Run(fmt.Sprintf("failStorage=%t", failStorage), func(t *testing.T) {
			work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
				return "result", nil
			}, function.WithName("work"))
			mdl := &persistReliabilityModel{
				name: "at-most-once-model",
				generate: func(_ context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
					ch := make(chan *model.Response, 1)
					msg := model.NewAssistantMessage("")
					msg.ToolCalls = []model.ToolCall{{
						ID:       "call-1",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					ch <- &model.Response{
						ID:      "r1",
						Object:  model.ObjectTypeChatCompletion,
						Done:    true,
						Choices: []model.Choice{{Message: msg}},
					}
					close(ch)
					return ch, nil
				},
			}

			runCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			var (
				pluginCalls atomic.Int32
				appendCalls atomic.Int32
				appendDone  = make(chan struct{})
			)
			baseSvc := inmemory.NewSessionService()
			defer baseSvc.Close()
			svc := &ctxCheckingSessionService{
				Service: baseSvc,
				onAppend: func(_ context.Context, sess *session.Session, evt *event.Event, next func() error) error {
					if evt == nil || !evt.IsToolResultResponse() {
						return next()
					}
					appendCalls.Add(1)
					// Hold AppendEvent across Run deadline so fallback races concurrently.
					<-runCtx.Done()
					time.Sleep(25 * time.Millisecond)
					defer close(appendDone)
					if failStorage {
						return errors.New("backend write failed")
					}
					return baseSvc.AppendEvent(context.Background(), sess, evt)
				},
			}
			plug := &persistReliabilityPlugin{
				name: "count",
				fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e != nil && e.IsToolResultResponse() {
						pluginCalls.Add(1)
					}
					return e, nil
				},
			}

			ag := llmagent.New("agent", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}))
			r := NewRunner("app-at-most-once", ag, WithSessionService(svc), WithPlugins(plug))
			defer r.Close()

			ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
			require.NoError(t, err)
			for range ch {
			}
			<-appendDone
			// Give detached fallback a brief moment to settle if still running.
			time.Sleep(40 * time.Millisecond)

			require.EqualValues(t, 1, pluginCalls.Load(), "OnEvent must run exactly once")
			require.EqualValues(t, 1, appendCalls.Load(), "AppendEvent must be called at most once")
		})
	}
}

func TestRunner_SlowToolFinishingAfterRunnerClearUsesRetainedAppender(t *testing.T) {
	runCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		// Finish AFTER runCtx expires so Runner exits and calls appender.Clear first.
		<-runCtx.Done()
		time.Sleep(30 * time.Millisecond)
		return "late-result", nil
	}, function.WithName("work"))

	mdl := &persistReliabilityModel{
		name: "late-tool",
		generate: func(_ context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			msg := model.NewAssistantMessage("")
			msg.ToolCalls = []model.ToolCall{{
				ID:       "call-1",
				Type:     "function",
				Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
			}}
			ch <- &model.Response{
				ID:      "r1",
				Object:  model.ObjectTypeChatCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: msg}},
			}
			close(ch)
			return ch, nil
		},
	}

	var (
		pluginCalls atomic.Int32
		appendCalls atomic.Int32
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			if err := next(); err != nil {
				return err
			}
			if evt != nil && evt.IsToolResultResponse() {
				appendCalls.Add(1)
			}
			return nil
		},
	}
	plug := &persistReliabilityPlugin{
		name: "redact",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				e.Choices[0].Message.Content = "late-redacted"
			}
			return e, nil
		},
	}

	ag := llmagent.New("agent", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}))
	r := NewRunner("app-late-tool", ag, WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}

	require.Eventually(t, func() bool {
		return appendCalls.Load() == 1
	}, 3*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, pluginCalls.Load())
	require.EqualValues(t, 1, appendCalls.Load())
}

func TestRunner_ParallelPerCallCompletedToolsAllPersistedAtDeadline(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(2)
	toolA := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		wg.Done()
		wg.Wait()
		return "raw-A", nil
	}, function.WithName("toolA"))
	toolB := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		wg.Done()
		wg.Wait()
		return "raw-B", nil
	}, function.WithName("toolB"))

	mdl := &persistReliabilityModel{
		name: "parallel-dl",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			if call == 1 {
				msg := model.NewAssistantMessage("")
				msg.ToolCalls = []model.ToolCall{
					{
						ID:       "call-A",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "toolA", Arguments: []byte(`{}`)},
					},
					{
						ID:       "call-B",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "toolB", Arguments: []byte(`{}`)},
					},
				}
				ch <- &model.Response{
					ID:      "r1",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: msg}},
				}
			} else {
				ch <- &model.Response{
					ID:      "r2",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
				}
			}
			close(ch)
			return ch, nil
		},
	}

	runCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	var (
		mu             sync.Mutex
		appendedByTool = map[string]int{}
		appendedBodies = map[string]string{}
		pluginByTool   = map[string]int{}
		firstStalled   atomic.Bool
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			if err := next(); err != nil {
				return err
			}
			if evt != nil && evt.IsToolResultResponse() {
				mu.Lock()
				for _, ch := range evt.Choices {
					if ch.Message.ToolID != "" {
						appendedByTool[ch.Message.ToolID]++
						appendedBodies[ch.Message.ToolID] = ch.Message.Content
					}
				}
				mu.Unlock()
			}
			return nil
		},
	}
	plug := &persistReliabilityPlugin{
		name: "stall-first-redact",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e == nil || !e.IsToolResultResponse() {
				return e, nil
			}
			toolID := e.Choices[0].Message.ToolID
			mu.Lock()
			pluginByTool[toolID]++
			mu.Unlock()
			if firstStalled.CompareAndSwap(false, true) {
				<-runCtx.Done()
			}
			e.Choices[0].Message.Content = "redacted-" + toolID
			return e, nil
		},
	}

	ag := llmagent.New(
		"parallel-agent",
		llmagent.WithModel(mdl),
		llmagent.WithTools([]tool.Tool{toolA, toolB}),
		llmagent.WithEnableParallelTools(true),
	)
	r := NewRunner("app-parallel-dl", ag, WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ch, err := r.Run(
		runCtx,
		"u1",
		"s1",
		model.NewUserMessage("run both"),
		agent.WithToolResultEventPerCallEnabled(true),
	)
	require.NoError(t, err)
	for range ch {
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return appendedByTool["call-A"] == 1 && appendedByTool["call-B"] == 1
	}, 3*time.Second, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, appendedByTool["call-A"])
	require.Equal(t, 1, appendedByTool["call-B"])
	require.Equal(t, "redacted-call-A", appendedBodies["call-A"])
	require.Equal(t, "redacted-call-B", appendedBodies["call-B"])
	require.Equal(t, 1, pluginByTool["call-A"])
	require.Equal(t, 1, pluginByTool["call-B"])
}

func TestRunner_RalphLoopBorrowsReceiptTrackerAcrossIterations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var toolCalls atomic.Int32
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		toolCalls.Add(1)
		return "ok", nil
	}, function.WithName("work"))

	mdl := &persistReliabilityModel{
		name: "ralph-receipt",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			switch call {
			case 1:
				msg := model.NewAssistantMessage("")
				msg.ToolCalls = []model.ToolCall{{
					ID:       "call-1",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
				}}
				ch <- &model.Response{ID: "r1", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}}
			case 2:
				ch <- &model.Response{ID: "r2", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("iter1")}}}
			default:
				ch <- &model.Response{ID: "r3", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("DONE")}}}
			}
			close(ch)
			return ch, nil
		},
	}

	svc := inmemory.NewSessionService()
	defer svc.Close()
	ag := llmagent.New("ralph-agent", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}))
	r := NewRunner(
		"app-ralph-receipt",
		ag,
		WithSessionService(svc),
		WithRalphLoop(RalphLoopConfig{MaxIterations: 2, CompletionPromise: "DONE"}),
	)
	defer r.Close()

	ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}
	require.EqualValues(t, 1, toolCalls.Load())
	require.GreaterOrEqual(t, mdl.calls.Load(), int32(3))
}

func TestEventPersistenceCoordinationUnitEdgeCases(t *testing.T) {
	require.Nil(t, cloneEventPreservingID(nil))
	var nilLoop *eventLoopContext
	require.Nil(t, nilLoop.persistenceDeduper())

	// Nil deduper guards.
	var nilDeduper *eventPersistenceDeduper
	rec, owner, snap, err := nilDeduper.claimPlugin(context.Background(), "e1")
	require.Nil(t, rec)
	require.True(t, owner)
	require.Nil(t, snap)
	require.NoError(t, err)
	nilDeduper.finishPlugin("e1", nil, nil)
	nilDeduper.releasePluginSnapshot("e1")
	pRec, proceed, already, fErr := nilDeduper.startFallback(context.Background(), "e1")
	require.Nil(t, pRec)
	require.True(t, proceed)
	require.False(t, already)
	require.NoError(t, fErr)

	// Plugin single-flight: waiter cancellation, snapshot reuse, released snapshot,
	// already-persisted short-circuit.
	var d eventPersistenceDeduper
	r1, o1, _, err := d.claimPlugin(context.TODO(), "ev-1")
	require.True(t, o1)
	require.NoError(t, err)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, oCancel, _, err := d.claimPlugin(canceledCtx, "ev-1")
	require.False(t, oCancel)
	require.ErrorIs(t, err, context.Canceled)

	ev := event.NewResponseEvent("inv", "agent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: model.NewToolMessage("c1", "w", "ok")}},
	})
	ev.ID = "ev-1"
	ev.ParentMetadata = &event.ParentInvocationMetadata{TriggerName: "w"}
	d.finishPlugin("ev-1", r1, ev)
	// Duplicate finishPlugin is a no-op.
	d.finishPlugin("ev-1", r1, nil)

	_, o2, gotSnap, err := d.claimPlugin(context.Background(), "ev-1")
	require.False(t, o2)
	require.NoError(t, err)
	require.Equal(t, "ev-1", gotSnap.ID)

	// Released snapshot before persistence marks errPersistenceAlreadyAttempted.
	d.releasePluginSnapshot("ev-1")
	_, o3, _, err := d.claimPlugin(context.Background(), "ev-1")
	require.False(t, o3)
	require.ErrorIs(t, err, errPersistenceAlreadyAttempted)

	// startFallback: in-flight wait, cancellation, already-attempted vs already-persisted.
	normRec, normProceed := d.start(context.Background(), "ev-inflight")
	require.True(t, normProceed)
	_, fbProceed, _, err := d.startFallback(canceledCtx, "ev-inflight")
	require.False(t, fbProceed)
	require.ErrorIs(t, err, context.Canceled)
	// Normal loop finishes with failure -> startFallback still declines second write (B1).
	d.markAttempted("ev-inflight")
	d.finish("ev-inflight", normRec, false)
	_, fbProceed, fbAlready, err := d.startFallback(context.Background(), "ev-inflight")
	require.False(t, fbProceed)
	require.False(t, fbAlready)
	require.ErrorIs(t, err, errPersistenceAlreadyAttempted)
	alreadyWait, waitErr := d.waitIfAttempted(context.Background(), "ev-inflight")
	require.False(t, alreadyWait)
	require.ErrorIs(t, waitErr, errPersistenceAlreadyAttempted)

	// Nil/empty guards on isPersisted, markAttempted, waitIfAttempted.
	require.False(t, nilDeduper.isPersisted("x"))
	nilDeduper.markAttempted("x")
	alreadyNil, errNil := nilDeduper.waitIfAttempted(context.Background(), "x")
	require.False(t, alreadyNil)
	require.NoError(t, errNil)
	require.False(t, d.isPersisted(""))
	d.markAttempted("")

	// waitIfAttempted waits on in-flight record and honors cancellation.
	inflightRec2, inflightOK2 := d.start(context.Background(), "ev-wait-2")
	require.True(t, inflightOK2)
	alreadyCancel, errCancel := d.waitIfAttempted(canceledCtx, "ev-wait-2")
	require.False(t, alreadyCancel)
	require.ErrorIs(t, errCancel, context.Canceled)
	d.finish("ev-wait-2", inflightRec2, true)
	alreadyDone, errDone := d.waitIfAttempted(context.TODO(), "ev-wait-2")
	require.True(t, alreadyDone)
	require.NoError(t, errDone)

	// Normal loop succeeds -> both startFallback and claimPlugin report already persisted.
	okRec, okProceed := d.start(context.Background(), "ev-ok")
	require.True(t, okProceed)
	d.finish("ev-ok", okRec, true)
	_, fbProceed, fbAlready, err = d.startFallback(context.Background(), "ev-ok")
	require.False(t, fbProceed)
	require.True(t, fbAlready)
	require.NoError(t, err)
	_, o4, _, err := d.claimPlugin(context.Background(), "ev-ok")
	require.False(t, o4)
	require.ErrorIs(t, err, errEventAlreadyPersisted)

	// Direct attachSessionAppenderWithDeduper non-dedupe, duplicate, canceled, and nil-event paths.
	svc := inmemory.NewSessionService()
	defer svc.Close()
	r := NewRunner("app-u", llmagent.New("a"), WithSessionService(svc)).(*runner)
	defer r.Close()
	sess, err := svc.CreateSession(context.Background(), session.Key{AppName: "app-u", UserID: "u", SessionID: "s"}, nil)
	require.NoError(t, err)
	inv := agent.NewInvocation(agent.WithInvocationSession(sess))
	r.attachSessionAppenderWithDeduper(inv, sess, &d)
	attached, err := appender.Invoke(context.Background(), inv, nil)
	require.True(t, attached)
	require.NoError(t, err)

	plainEvt := event.NewResponseEvent(inv.InvocationID, "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("hi")}},
	})
	attached, err = appender.Invoke(context.Background(), inv, plainEvt)
	require.True(t, attached)
	require.NoError(t, err)
	// Duplicate non-dedupe invoke with same already-persisted event ID is a no-op.
	attached, err = appender.Invoke(context.Background(), inv, plainEvt)
	require.True(t, attached)
	require.NoError(t, err)
	// Non-dedupe invoke canceled while same ID is in-flight returns ctx.Err().
	inFlightAppRec, okInFlightApp := d.start(context.Background(), "ev-app-inflight")
	require.True(t, okInFlightApp)
	inFlightAppEvt := cloneEventPreservingID(plainEvt)
	inFlightAppEvt.ID = "ev-app-inflight"
	attached, err = appender.Invoke(canceledCtx, inv, inFlightAppEvt)
	require.True(t, attached)
	require.ErrorIs(t, err, context.Canceled)
	d.finish("ev-app-inflight", inFlightAppRec, false)

	// restoreFallbackRoutingMetadata nil guard and metadata preservation.
	restoreFallbackRoutingMetadata(nil, nil, nil, false, false)
	dst := event.New("other", "a")
	src := &event.Event{RequestID: "req-1", InvocationID: "inv-1", ParentInvocationID: "p-1", Branch: "b-1", FilterKey: "f-1"}
	restoreFallbackRoutingMetadata(dst, src, &event.ParentInvocationMetadata{TriggerName: "t"}, true, true)
	require.Equal(t, "req-1", dst.RequestID)
	require.Equal(t, "t", dst.ParentMetadata.TriggerName)
	require.True(t, toolresultround.IsIncomplete(dst))

	// applyEventPluginsCoordinated non-owner branches.
	loop := &eventLoopContext{invocation: inv, sharedPersistedEvents: &d}
	gotCoord := r.applyEventPluginsCoordinated(context.Background(), loop, ev, "ev-ok", false, false, false)
	require.Same(t, ev, gotCoord)
	ev2 := cloneEventPreservingID(ev)
	ev2.ID = "ev-2"
	r2, _, _, _ := d.claimPlugin(context.Background(), "ev-2")
	d.finishPlugin("ev-2", r2, ev2)
	gotCoord2 := r.applyEventPluginsCoordinated(context.Background(), loop, ev, "ev-2", false, false, false)
	require.Equal(t, "ev-2", gotCoord2.ID)
	// Already-persisted event with retained snapshot still returns snapshot for client forwarding.
	p2Rec, p2OK := d.start(context.Background(), "ev-2")
	require.True(t, p2OK)
	d.finish("ev-2", p2Rec, true)
	gotCoord3 := r.applyEventPluginsCoordinated(context.Background(), loop, ev, "ev-2", false, false, false)
	require.Equal(t, "ev-2", gotCoord3.ID)
}

// pausedProducerCtx pauses the producer right after sending onto out, before
// entering Phase 1 select, so Runner's deadline handoff runs concurrently.
type pausedProducerCtx struct {
	context.Context
	checks int
	resume chan struct{}
}

func (c *pausedProducerCtx) Done() <-chan struct{} {
	c.checks++
	if c.checks == 3 {
		<-c.resume
	}
	return c.Context.Done()
}

func TestRunner_DeadlineHandoffNeverAcknowledgesSuccess(t *testing.T) {
	var falseSuccess int
	for i := 0; i < 60; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Millisecond)
		producer := &pausedProducerCtx{Context: ctx, resume: make(chan struct{})}
		tracker := receipt.NewTracker()
		sess, inv, _ := newPersistenceDedupTestInput()
		receipt.Attach(inv, tracker)
		evt := event.NewResponseEvent(inv.InvocationID, "a", &model.Response{
			Choices: []model.Choice{{Message: model.NewToolMessage("id", "work", "output")}},
		})
		evt.RequiresCompletion = true
		out := make(chan *event.Event, 1)
		result := make(chan error, 1)
		go func() { result <- tracker.EmitAndWait(producer, inv, out, evt, time.Second) }()
		select {
		case <-out:
		case <-time.After(time.Second):
			cancel()
			t.Fatal("event was not emitted")
		}
		<-ctx.Done()
		service := &mockSessionService{}
		r := &runner{sessionService: service}
		loop := &eventLoopContext{sess: sess, invocation: inv, sharedPersistedEvents: &eventPersistenceDeduper{}}
		err := r.processSingleAgentEvent(ctx, loop, evt)
		close(producer.resume)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Empty(t, service.appendEventCalls)
		select {
		case got := <-result:
			if got == nil {
				falseSuccess++
			} else {
				require.ErrorIs(t, got, context.DeadlineExceeded)
			}
		case <-time.After(time.Second):
			t.Fatal("producer stuck")
		}
	}
	require.Zero(t, falseSuccess, "Runner deadline handoff must never acknowledge nil success")
}

func TestRunner_PartialStreamingEventsDoNotRetainAttemptedIDs(t *testing.T) {
	sess, inv, _ := newPersistenceDedupTestInput()
	service := &mockSessionService{}
	r := &runner{sessionService: service}
	d := &eventPersistenceDeduper{}
	for i := 0; i < 10000; i++ {
		chunk := event.NewResponseEvent(inv.InvocationID, "a", &model.Response{
			IsPartial: true,
			Object:    model.ObjectTypeChatCompletionChunk,
			Choices:   []model.Choice{{Delta: model.NewAssistantMessage("token")}},
		})
		require.False(t, r.handleEventPersistenceOnceWithKey(context.Background(), inv, sess, sess, chunk, chunk.ID, d))
	}
	require.Empty(t, service.appendEventCalls)
	require.Empty(t, d.records)
	require.Empty(t, d.attempted, "partial responses never reached AppendEvent and must not retain IDs")
}
