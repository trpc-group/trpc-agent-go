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
	"fmt"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarydiag"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

// summaryJob represents a job for async summary extraction.
type summaryJob struct {
	ctx       context.Context
	filterKey string
	force     bool
	session   *session.Session
}

// AsyncSummaryWorker manages async summary workers.
type AsyncSummaryWorker struct {
	config   AsyncSummaryConfig
	jobChans []chan *summaryJob
	wg       sync.WaitGroup
	mu       sync.RWMutex
	started  bool
}

// AsyncSummaryConfig contains configuration for async summary worker.
type AsyncSummaryConfig struct {
	// PreTailoringWrites is set only by backends fencing stale cutoffs and session recreation.
	PreTailoringWrites    bool
	Summarizer            summary.SessionSummarizer
	AsyncSummaryNum       int
	SummaryQueueSize      int
	SummaryJobTimeout     time.Duration
	SummaryDispatchPolicy SummaryDispatchPolicy
	CreateSummaryFunc     func(context.Context, *session.Session, string, bool) error
}

// DetachContext clones ctx and strips cancellation for asynchronous summary work.
func DetachContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithoutCancel(agent.CloneContext(ctx))
}

func (c AsyncSummaryConfig) hasSummarizer() bool {
	return HasSummarizer(c.Summarizer)
}

// NewAsyncSummaryWorker creates a new async summary worker.
func NewAsyncSummaryWorker(config AsyncSummaryConfig) *AsyncSummaryWorker {
	return &AsyncSummaryWorker{
		config: config,
	}
}

// Start starts the async summary workers.
func (w *AsyncSummaryWorker) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return
	}
	if !w.config.hasSummarizer() {
		return
	}
	num := w.config.AsyncSummaryNum
	if num <= 0 {
		num = 1
	}
	queueSize := w.config.SummaryQueueSize
	if queueSize <= 0 {
		queueSize = 10
	}
	w.jobChans = make([]chan *summaryJob, num)
	for i := 0; i < num; i++ {
		w.jobChans[i] = make(chan *summaryJob, queueSize)
	}
	w.wg.Add(num)
	for _, ch := range w.jobChans {
		go func(ch chan *summaryJob) {
			defer w.wg.Done()
			for job := range ch {
				w.processJob(job)
			}
		}(ch)
	}
	w.started = true
}

// Stop stops all async summary workers.
func (w *AsyncSummaryWorker) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started || len(w.jobChans) == 0 {
		return
	}
	for _, ch := range w.jobChans {
		close(ch)
	}
	w.wg.Wait()
	w.jobChans = nil
	w.started = false
}

// EnqueueJob enqueues a summary job for async processing.
func (w *AsyncSummaryWorker) EnqueueJob(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	force bool,
) error {
	if !w.config.hasSummarizer() {
		ReportPreTailoringQueueUnavailable(ctx, "worker_unavailable")
		return nil
	}

	if sess == nil {
		return errors.New("nil session")
	}
	ctx = w.config.SummaryDispatchPolicy.contextForDispatch(ctx, filterKey)
	if summaryview.IsPreTailoring(ctx) && !w.config.PreTailoringWrites {
		ReportPreTailoringQueueUnavailable(ctx, "worker_unavailable")
		return nil
	}

	key := session.Key{AppName: sess.AppName, UserID: sess.UserID, SessionID: sess.ID}
	if err := key.CheckSessionKey(); err != nil {
		return fmt.Errorf("check session key failed: %w", err)
	}

	// Create job with detached context.
	job := &summaryJob{
		ctx:       DetachContext(ctx),
		filterKey: filterKey,
		force:     force,
		session:   sess,
	}

	// Try to enqueue the job asynchronously.
	enqueueFailure := w.tryEnqueueJob(ctx, job)
	if enqueueFailure == "" {
		return nil
	}

	// A pre-tailoring recovery is explicitly asynchronous. Do not wait
	// on the summary model when the queue has no room.
	if summaryview.IsPreTailoring(ctx) {
		ReportPreTailoringQueueUnavailable(ctx, enqueueFailure)
		return nil
	}
	// A view retained only for the async worker must not bypass the sync
	// binding rules when the worker cannot accept it.
	if summaryview.IsNormalizationAsyncOnly(ctx) {
		return nil
	}
	// Fall back to synchronous processing using the same detached context that
	// async workers would consume.
	log.DebugfContext(ctx, "summary job queue full, processing synchronously")
	return w.runJob(job)
}

// tryEnqueueJob attempts to enqueue a summary job.
// Uses RLock to prevent race with Stop() which closes channels under Lock().
func (w *AsyncSummaryWorker) tryEnqueueJob(ctx context.Context, job *summaryJob) string {
	if ctx.Err() != nil {
		return "context_error"
	}

	// Hold read lock during channel send to prevent race with Stop().
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.started || len(w.jobChans) == 0 {
		return "worker_unavailable"
	}

	// Select a channel using hash distribution.
	index := job.session.Hash % len(w.jobChans)

	select {
	case w.jobChans[index] <- job:
		return ""
	default:
		return "queue_full"
	}
}

// processJob processes a single summary job.
func (w *AsyncSummaryWorker) processJob(job *summaryJob) {
	defer func() {
		if r := recover(); r != nil {
			if summaryview.IsPreTailoring(job.ctx) {
				summarydiag.PreTailoringResult{Stage: "worker", Outcome: "failed", Reason: "worker_panic", RemainingEvents: -1}.Report(job.ctx)
				return
			}
			log.ErrorfContext(context.Background(), log.PanicPrefix+" panic in summary worker: %v", r)
		}
	}()

	if err := w.runJob(job); err != nil {
		logCtx := job.ctx
		if logCtx == nil {
			logCtx = context.Background()
		}
		if summaryview.IsPreTailoring(logCtx) || isActiveSessionMissing(err) {
			// The attempt already reports why this result was not stored.
			return
		}
		log.WarnfContext(logCtx, "summary worker failed to create session summary: %v", err)
	}
}

func (w *AsyncSummaryWorker) runJob(job *summaryJob) error {
	ctx := job.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := w.config.SummaryJobTimeout
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if summaryview.IsPreTailoring(ctx) {
		return w.runPreTailoringJob(ctx, job)
	}

	return createSessionSummaryWithCascade(ctx, job.session, job.filterKey,
		job.force, w.config.SummaryDispatchPolicy, w.config.CreateSummaryFunc)
}
