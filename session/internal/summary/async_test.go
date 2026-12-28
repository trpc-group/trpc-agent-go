//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summary

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarytrigger"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

type mockSummarizer struct {
	shouldSummarize bool
	summaryText     string
	err             error
}

func (m *mockSummarizer) ShouldSummarize(_ *session.Session) bool {
	return m.shouldSummarize
}

func (m *mockSummarizer) Summarize(_ context.Context, _ *session.Session) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	return m.summaryText, nil
}

func (m *mockSummarizer) FilterEventsForSummary(events []event.Event) []event.Event {
	return events
}

func (m *mockSummarizer) SetPrompt(prompt string) {}

func (m *mockSummarizer) SetModel(mdl model.Model) {}

func (m *mockSummarizer) Metadata() map[string]any { return nil }

func TestDetachContext_PreservesRequestStart(t *testing.T) {
	startedAt := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	ctx = summarytrigger.ContextWithRequestStart(ctx, summarytrigger.RequestStart{
		RequestID: "request-1",
		StartedAt: startedAt,
	})

	detached := DetachContext(ctx)
	cancel()

	assert.NoError(t, detached.Err())
	requestStart, ok := summarytrigger.RequestStartFromContext(detached)
	require.True(t, ok)
	assert.Equal(t, "request-1", requestStart.RequestID)
	assert.Equal(t, startedAt, requestStart.StartedAt)
}

func TestNewAsyncSummaryWorker(t *testing.T) {
	summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
	config := AsyncSummaryConfig{
		Summarizer:        summarizer,
		AsyncSummaryNum:   2,
		SummaryQueueSize:  10,
		SummaryJobTimeout: time.Second,
		CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
			return nil
		},
	}

	worker := NewAsyncSummaryWorker(config)
	require.NotNil(t, worker)
	assert.Equal(t, config.Summarizer, worker.config.Summarizer)
	assert.Equal(t, config.AsyncSummaryNum, worker.config.AsyncSummaryNum)
	assert.Equal(t, config.SummaryQueueSize, worker.config.SummaryQueueSize)
	assert.Equal(t, config.SummaryJobTimeout, worker.config.SummaryJobTimeout)
	assert.NotNil(t, worker.config.CreateSummaryFunc)
	assert.False(t, worker.started)
	assert.Nil(t, worker.jobChans)
}

func TestAsyncSummaryWorker_Start(t *testing.T) {
	t.Run("start successfully", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   3,
			SummaryQueueSize:  5,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()

		assert.True(t, worker.started)
		assert.Len(t, worker.jobChans, 3)
		for i, ch := range worker.jobChans {
			assert.NotNil(t, ch, "Channel %d should not be nil", i)
			assert.Equal(t, 5, cap(ch), "Channel %d should have capacity 5", i)
		}

		worker.Stop()
	})

	t.Run("start with nil summarizer", func(t *testing.T) {
		config := AsyncSummaryConfig{
			Summarizer:        nil,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()

		assert.False(t, worker.started)
		assert.Nil(t, worker.jobChans)
	})

	t.Run("start with default values", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   0, // Should default to 1
			SummaryQueueSize:  0, // Should default to 10
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()

		assert.True(t, worker.started)
		assert.Len(t, worker.jobChans, 1)
		assert.Equal(t, 10, cap(worker.jobChans[0]))

		worker.Stop()
	})

	t.Run("start multiple times", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		chans1 := worker.jobChans

		worker.Start() // Second call should not recreate channels
		chans2 := worker.jobChans

		assert.Equal(t, chans1, chans2, "Channels should not be recreated")

		worker.Stop()
	})
}

func TestAsyncSummaryWorker_Stop(t *testing.T) {
	t.Run("stop successfully", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		assert.True(t, worker.started)

		worker.Stop()
		assert.False(t, worker.started)
		assert.Nil(t, worker.jobChans)
	})

	t.Run("stop when not started", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		require.NotPanics(t, func() {
			worker.Stop()
		})
	})

	t.Run("stop multiple times", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		worker.Stop()

		require.NotPanics(t, func() {
			worker.Stop()
			worker.Stop()
		})
	})
}

func TestEnqueueJobNormalizationUsesOrdinarySyncFallback(t *testing.T) {
	sess := &session.Session{ID: "session", AppName: "app", UserID: "user"}
	inv := agent.NewInvocation()
	inv.Session, inv.AgentName, inv.Branch = sess, "agent", "agent"
	msg := model.NewUserMessage("approved")
	summaryview.AttachProjection(inv, &summaryview.View{
		SessionID: sess.ID, FilterKey: sess.AppName, ContentRequestLength: 1,
		Items: []summaryview.Item{{Message: msg}},
	})
	summaryview.Finalize(inv, &model.Request{Messages: []model.Message{msg}}, 100)
	ordinary := summaryview.ContextForAsyncSummary(context.Background(), inv)
	summaryview.RetainAfterNormalization(inv)
	asyncOnly := summaryview.ContextForAsyncSummary(context.Background(), inv)
	require.False(t, summaryview.IsNormalizationAsyncOnly(ordinary))
	require.True(t, summaryview.IsNormalizationAsyncOnly(asyncOnly))

	for _, tc := range []struct {
		name      string
		ctx       context.Context
		queueFull bool
		wantSync  bool
	}{
		{"async-only-full", asyncOnly, true, true},
		{"ordinary-full", ordinary, true, true},
		{"async-only-admitted", asyncOnly, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testErr := errors.New("summary ran on the caller")
			var calls int
			config := AsyncSummaryConfig{
				Summarizer: &mockSummarizer{},
				CreateSummaryFunc: func(ctx context.Context, _ *session.Session, _ string, _ bool) error {
					view, ok := summaryview.FromContext(ctx)
					require.True(t, ok)
					require.Equal(t, tc.name != "async-only-full", view.Bound)
					require.Equal(t, !tc.queueFull, summaryview.IsNormalizationAsyncOnly(ctx))
					calls++
					return testErr
				},
			}
			worker := NewAsyncSummaryWorker(config)
			// Keep the consumer stopped so queue capacity is deterministic.
			queue := make(chan *summaryJob, 1)
			worker.started, worker.jobChans = true, []chan *summaryJob{queue}
			var older *summaryJob
			if tc.queueFull {
				older = &summaryJob{session: sess}
				queue <- older
			}

			err := worker.EnqueueJob(tc.ctx, sess, sess.AppName, false)
			if tc.wantSync {
				require.ErrorIs(t, err, testErr)
				require.Equal(t, 1, calls)
			} else {
				require.NoError(t, err)
				require.Zero(t, calls)
			}
			require.Len(t, queue, 1)
			job := <-queue
			if tc.queueFull {
				require.Same(t, older, job, "the existing job must not be replaced")
				return
			}
			require.True(t, summaryview.IsNormalizationAsyncOnly(job.ctx))
			require.ErrorIs(t, worker.runJob(job), testErr, "the async worker can still use the view")
			require.Equal(t, 1, calls)
		})
	}

	t.Run("no worker uses ordinary full-session fallback", func(t *testing.T) {
		var targets []string
		err := CreateSessionSummaryWithCascade(asyncOnly, sess, sess.AppName, false,
			NewSummaryDispatchPolicy([]string{}, true),
			func(ctx context.Context, _ *session.Session, target string, _ bool) error {
				targets = append(targets, target)
				view, ok := summaryview.FromContext(ctx)
				require.True(t, ok)
				require.False(t, view.Bound)
				require.False(t, summaryview.IsNormalizationAsyncOnly(ctx))
				return nil
			})
		require.NoError(t, err)
		require.Equal(t, []string{session.SummaryFilterKeyAllContents}, targets)
	})
	t.Run("full-session-only dispatch keeps ordinary view", func(t *testing.T) {
		worker := NewAsyncSummaryWorker(AsyncSummaryConfig{
			Summarizer:            &mockSummarizer{},
			SummaryDispatchPolicy: NewSummaryDispatchPolicy([]string{}, true),
		})
		queue := make(chan *summaryJob, 1)
		worker.started, worker.jobChans = true, []chan *summaryJob{queue}
		require.NoError(t, worker.EnqueueJob(asyncOnly, sess, sess.AppName, false))
		require.Len(t, queue, 1)
		ctx := (<-queue).ctx
		view, ok := summaryview.FromContext(ctx)
		require.True(t, ok)
		require.False(t, view.Bound)
		require.False(t, summaryview.IsNormalizationAsyncOnly(ctx))
	})
}

func TestAsyncSummaryWorker_EnqueueJob(t *testing.T) {
	t.Run("enqueue successfully", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		var mu sync.Mutex
		var createSummaryCalled bool
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				mu.Lock()
				createSummaryCalled = true
				mu.Unlock()
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.NoError(t, err)

		// Wait for async processing
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		assert.True(t, createSummaryCalled)
		mu.Unlock()
	})

	t.Run("enqueue with nil summarizer", func(t *testing.T) {
		config := AsyncSummaryConfig{
			Summarizer:        nil,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.NoError(t, err)
	})

	t.Run("enqueue with nil session", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		err := worker.EnqueueJob(context.Background(), nil, "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nil session")
	})

	t.Run("enqueue with invalid session key", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		sess := &session.Session{
			ID:      "", // Invalid: empty session ID
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "check session key failed")
	})

	t.Run("enqueue when not started - fallback to sync", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		var mu sync.Mutex
		var createSummaryCalled bool
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   2,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				mu.Lock()
				createSummaryCalled = true
				mu.Unlock()
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		// Don't call Start()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.NoError(t, err)
		mu.Lock()
		assert.True(t, createSummaryCalled, "Should fallback to synchronous processing")
		mu.Unlock()
	})

	t.Run("enqueue when queue full - fallback to sync", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		var mu sync.Mutex
		var syncCalled bool
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   1,
			SummaryQueueSize:  1, // Small queue
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				mu.Lock()
				syncCalled = true
				mu.Unlock()
				time.Sleep(10 * time.Millisecond) // Block to fill queue
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		// Fill the queue
		_ = worker.EnqueueJob(context.Background(), sess, "", false)

		// This should fallback to sync
		mu.Lock()
		syncCalled = false
		mu.Unlock()
		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.NoError(t, err)
		mu.Lock()
		assert.True(t, syncCalled, "Should fallback to synchronous processing when queue is full")
		mu.Unlock()
	})

	t.Run("enqueue with cancelled context", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   1,
			SummaryQueueSize:  1,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		// Fill the queue
		_ = worker.EnqueueJob(context.Background(), sess, "", false)

		ctx, cancel := context.WithCancel(context.Background())
		cancel() // Cancel immediately

		err := worker.EnqueueJob(ctx, sess, "", false)
		require.NoError(t, err) // Should fallback to sync, not error
	})

	t.Run("fallback detaches parent cancel and applies job timeout", func(t *testing.T) {
		type traceKey string
		const key traceKey = "trace-marker"

		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		var captured any
		var deadlineSet bool
		var doneNil bool
		var ctxErr error
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   1,
			SummaryQueueSize:  1,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(ctx context.Context, _ *session.Session, _ string, _ bool) error {
				captured = ctx.Value(key)
				_, deadlineSet = ctx.Deadline()
				doneNil = ctx.Done() == nil
				ctxErr = ctx.Err()
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		parentCtx, cancel := context.WithTimeout(
			context.WithValue(context.Background(), key, "trace-value"),
			time.Second,
		)
		cancel()

		err := worker.EnqueueJob(parentCtx, sess, "", false)
		require.NoError(t, err)
		assert.Equal(t, "trace-value", captured)
		assert.True(t, deadlineSet)
		assert.False(t, doneNil)
		assert.NoError(t, ctxErr)
	})

	t.Run("synchronous fallback honors summary job timeout", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			SummaryJobTimeout: 10 * time.Millisecond,
			CreateSummaryFunc: func(ctx context.Context, _ *session.Session, _ string, _ bool) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}
		worker := NewAsyncSummaryWorker(config)
		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("cascade targets share the summary job deadline", func(t *testing.T) {
		const filterKey = "branch1"
		var calls []string
		var deadlines []time.Time
		config := AsyncSummaryConfig{
			Summarizer:            &mockSummarizer{shouldSummarize: true, summaryText: "test"},
			SummaryJobTimeout:     20 * time.Millisecond,
			SummaryDispatchPolicy: NewSummaryDispatchPolicy(nil, true),
			CreateSummaryFunc: func(
				ctx context.Context,
				sess *session.Session,
				target string,
				_ bool,
			) error {
				calls = append(calls, target)
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				deadlines = append(deadlines, deadline)
				if target == filterKey {
					sess.SummariesMu.Lock()
					sess.Summaries[target] = &session.Summary{
						Summary:   "branch summary",
						UpdatedAt: time.Now(),
					}
					sess.SummariesMu.Unlock()
					recordSummaryMaterialized(ctx, target)
					return nil
				}
				<-ctx.Done()
				return ctx.Err()
			},
		}
		worker := NewAsyncSummaryWorker(config)
		sess := &session.Session{
			ID:      "deadline-session",
			AppName: "test-app",
			UserID:  "test-user",
			Events: []event.Event{
				{FilterKey: filterKey, Version: event.CurrentVersion},
				{FilterKey: "branch2", Version: event.CurrentVersion},
			},
			Summaries: make(map[string]*session.Summary),
		}

		err := worker.runJob(&summaryJob{
			ctx:       context.Background(),
			filterKey: filterKey,
			session:   sess,
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, []string{filterKey, ""}, calls)
		require.Len(t, deadlines, 2)
		require.True(t, deadlines[0].Equal(deadlines[1]))
	})

	t.Run("enqueue with filter key", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		filterKeyCh := make(chan string, 10)
		config := AsyncSummaryConfig{
			Summarizer:            summarizer,
			AsyncSummaryNum:       2,
			SummaryQueueSize:      10,
			SummaryJobTimeout:     time.Second,
			SummaryDispatchPolicy: NewSummaryDispatchPolicy(nil, true),
			CreateSummaryFunc: func(ctx context.Context, sess *session.Session, fk string, _ bool) error {
				filterKeyCh <- fk
				if fk != session.SummaryFilterKeyAllContents {
					sess.SummariesMu.Lock()
					if sess.Summaries == nil {
						sess.Summaries = make(map[string]*session.Summary)
					}
					sess.Summaries[fk] = &session.Summary{
						Summary:   "branch summary",
						UpdatedAt: time.Now(),
					}
					sess.SummariesMu.Unlock()
					recordSummaryMaterialized(ctx, fk)
				}
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		now := time.Now()
		// Use NewSession to properly initialize Hash field.
		sess := session.NewSession("test-app", "test-user", "test-session")
		// Add events with multiple filterKeys to ensure cascade creates both summaries.
		// Set Version to CurrentVersion so Filter() uses FilterKey instead of Branch.
		sess.Events = []event.Event{
			{FilterKey: "branch1", Timestamp: now.Add(-2 * time.Minute), Version: event.CurrentVersion,
				Response: &model.Response{Choices: []model.Choice{{Message: model.Message{Content: "e1"}}}}},
			{FilterKey: "branch2", Timestamp: now.Add(-1 * time.Minute), Version: event.CurrentVersion,
				Response: &model.Response{Choices: []model.Choice{{Message: model.Message{Content: "e2"}}}}},
		}

		err := worker.EnqueueJob(context.Background(), sess, "branch1", false)
		require.NoError(t, err)

		// Should create both branch1 and full-session summary (cascade).
		seenBranch := false
		seenFull := false
		assert.Eventually(t, func() bool {
			select {
			case fk := <-filterKeyCh:
				switch fk {
				case "branch1":
					seenBranch = true
				case "":
					seenFull = true
				}
			default:
			}
			return seenBranch && seenFull
		}, 2*time.Second, 10*time.Millisecond, "expected CreateSummaryFunc to be called for both branch and full-session summaries")
	})

	t.Run("enqueue clones context before detaching cancelation", func(t *testing.T) {
		type cloneKey string
		const key cloneKey = "clone-marker"

		agent.SetGoroutineContextCloner(func(ctx context.Context) context.Context {
			return context.WithValue(ctx, key, "cloned")
		})
		defer agent.SetGoroutineContextCloner(nil)

		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		done := make(chan struct{})
		var captured any
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   1,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(ctx context.Context, _ *session.Session, _ string, _ bool) error {
				captured = ctx.Value(key)
				close(done)
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.NoError(t, err)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for async summary worker to process job")
		}

		assert.Equal(t, "cloned", captured)
	})
}

func TestAsyncSummaryWorker_ProcessJob(t *testing.T) {
	t.Run("process job successfully", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		var mu sync.Mutex
		var createSummaryCalled bool
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   1,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				mu.Lock()
				createSummaryCalled = true
				mu.Unlock()
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.NoError(t, err)

		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		assert.True(t, createSummaryCalled)
		mu.Unlock()
	})

	t.Run("process job with error", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   1,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				return errors.New("create summary failed")
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.NoError(t, err) // Enqueue should succeed

		// Wait for processing - should not panic
		time.Sleep(50 * time.Millisecond)
	})

	t.Run("process job with timeout", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   1,
			SummaryQueueSize:  10,
			SummaryJobTimeout: 10 * time.Millisecond,
			CreateSummaryFunc: func(ctx context.Context, _ *session.Session, _ string, _ bool) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(100 * time.Millisecond):
					return nil
				}
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		sess := &session.Session{
			ID:      "test-session",
			AppName: "test-app",
			UserID:  "test-user",
		}

		err := worker.EnqueueJob(context.Background(), sess, "", false)
		require.NoError(t, err)

		// Wait for processing - should timeout but not panic
		time.Sleep(100 * time.Millisecond)
	})

	t.Run("process job with nil context", func(t *testing.T) {
		summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
		var mu sync.Mutex
		var createSummaryCalled bool
		config := AsyncSummaryConfig{
			Summarizer:        summarizer,
			AsyncSummaryNum:   1,
			SummaryQueueSize:  10,
			SummaryJobTimeout: time.Second,
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				mu.Lock()
				createSummaryCalled = true
				mu.Unlock()
				return nil
			},
		}

		worker := NewAsyncSummaryWorker(config)
		worker.Start()
		defer worker.Stop()

		// Manually create a job with nil context
		job := &summaryJob{
			ctx:       nil,
			filterKey: "",
			force:     false,
			session: &session.Session{
				ID:      "test-session",
				AppName: "test-app",
				UserID:  "test-user",
			},
		}

		// Manually enqueue to test nil context handling
		worker.jobChans[0] <- job

		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		assert.True(t, createSummaryCalled)
		mu.Unlock()
	})

	t.Run("process failed job with nil context", func(t *testing.T) {
		var createSummaryCalled bool
		worker := NewAsyncSummaryWorker(AsyncSummaryConfig{
			Summarizer: &mockSummarizer{shouldSummarize: true},
			CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
				createSummaryCalled = true
				return errors.New("create summary failed")
			},
		})

		worker.processJob(&summaryJob{
			ctx: nil,
			session: &session.Session{
				ID:      "test-session",
				AppName: "test-app",
				UserID:  "test-user",
			},
		})

		assert.True(t, createSummaryCalled)
	})
}

func TestAsyncSummaryWorker_ConcurrentEnqueue(t *testing.T) {
	summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
	var mu sync.Mutex
	var callCount int
	config := AsyncSummaryConfig{
		Summarizer:        summarizer,
		AsyncSummaryNum:   3,
		SummaryQueueSize:  10,
		SummaryJobTimeout: time.Second,
		CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
			mu.Lock()
			callCount++
			mu.Unlock()
			return nil
		},
	}

	worker := NewAsyncSummaryWorker(config)
	worker.Start()
	defer worker.Stop()

	const numJobs = 20
	var wg sync.WaitGroup
	wg.Add(numJobs)

	for i := 0; i < numJobs; i++ {
		go func(i int) {
			defer wg.Done()
			sess := &session.Session{
				ID:      "test-session",
				AppName: "test-app",
				UserID:  "test-user",
			}
			err := worker.EnqueueJob(context.Background(), sess, "", false)
			assert.NoError(t, err)
		}(i)
	}

	wg.Wait()
	time.Sleep(100 * time.Millisecond) // Wait for processing

	mu.Lock()
	assert.GreaterOrEqual(t, callCount, numJobs)
	mu.Unlock()
}

func TestAsyncSummaryWorker_EnqueueJob_RaceWithStop(t *testing.T) {
	summarizer := &mockSummarizer{shouldSummarize: true, summaryText: "test"}
	var mu sync.Mutex
	callCount := 0

	config := AsyncSummaryConfig{
		Summarizer:        summarizer,
		AsyncSummaryNum:   1,
		SummaryQueueSize:  10,
		SummaryJobTimeout: time.Second,
		CreateSummaryFunc: func(ctx context.Context, sess *session.Session, filterKey string, force bool) error {
			mu.Lock()
			callCount++
			mu.Unlock()
			return nil
		},
	}

	worker := NewAsyncSummaryWorker(config)
	worker.Start()

	sess := &session.Session{
		ID:      "test-session",
		AppName: "test-app",
		UserID:  "test-user",
	}

	// Concurrent EnqueueJob and Stop calls.
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = worker.EnqueueJob(context.Background(), sess, "", false)
		}()
		go func() {
			defer wg.Done()
			worker.Stop()
		}()
		// Restart for next iteration.
		time.Sleep(1 * time.Millisecond)
		worker.Start()
	}
	wg.Wait()
}
