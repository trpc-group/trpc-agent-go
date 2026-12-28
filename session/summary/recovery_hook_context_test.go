//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summary

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type blockingRecoveryModel struct {
	started chan context.Context
	partial bool
}

func (*blockingRecoveryModel) Info() model.Info { return model.Info{} }

func (m *blockingRecoveryModel) GenerateContent(ctx context.Context, _ *model.Request) (<-chan *model.Response, error) {
	out := make(chan *model.Response, 1)
	if m.partial {
		out <- &model.Response{Choices: []model.Choice{{Message: model.NewAssistantMessage("partial summary")}}}
	}
	m.started <- ctx
	return out, nil
}

func TestRecoveryHooksRespectBothContextLifetimes(t *testing.T) {
	type valueKey struct{}
	for _, tc := range []struct{ hook, stop string }{
		{"pre", "worker deadline"},
		{"before", "worker deadline"},
		{"before", "earlier business deadline"},
		{"before", "worker cancel"},
		{"before", "business cancel"},
		{"after", "worker deadline"},
		{"after", "business cancel"},
	} {
		t.Run(tc.hook+"/"+tc.stop, func(t *testing.T) {
			sess, ctx := scopedToolProjectionFixture(t, "short tool result")
			// Compare deadline propagation while both contexts are live.
			// Only cancel after dispatch, so scheduler delays cannot change
			// which path this test exercises.
			worker, stopWorker := context.WithTimeout(ctx, time.Hour)
			defer stopWorker()

			business := context.WithValue(context.Background(), valueKey{}, "kept")
			var stopBusiness context.CancelFunc
			if tc.stop == "earlier business deadline" {
				business, stopBusiness = context.WithTimeout(business, 30*time.Minute)
			} else {
				business, stopBusiness = context.WithCancel(business)
			}
			defer stopBusiness()

			hookRan := make(chan struct{}, 1)
			fake := &blockingRecoveryModel{started: make(chan context.Context, 1), partial: tc.hook == "after"}
			var opts []Option
			switch tc.hook {
			case "pre":
				opts = append(opts, WithPreSummaryHook(func(in *PreSummaryHookContext) error {
					in.Ctx = business
					hookRan <- struct{}{}
					return nil
				}))
			case "before":
				opts = append(opts, WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
					func(context.Context, *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
						hookRan <- struct{}{}
						return &model.BeforeModelResult{Context: business}, nil
					},
				)))
			case "after":
				opts = append(opts, WithModelCallbacks(model.NewCallbacks().RegisterAfterModel(
					func(context.Context, *model.AfterModelArgs) (*model.AfterModelResult, error) {
						hookRan <- struct{}{}
						return &model.AfterModelResult{Context: business}, nil
					},
				)))
			}

			type outcome struct {
				summary string
				err     error
			}
			result := make(chan outcome, 1)
			go func() {
				text, err := NewSummarizer(fake, opts...).Summarize(worker, sess)
				result <- outcome{text, err}
			}()

			watchdog := time.NewTimer(2 * time.Second)
			defer watchdog.Stop()
			var modelCtx context.Context
			select {
			case modelCtx = <-fake.started:
			case <-watchdog.C:
				t.Fatal("summary model did not start")
			}
			select {
			case <-hookRan:
			case <-watchdog.C:
				t.Fatal("summary hook did not run")
			}
			if tc.hook != "after" {
				require.Equal(t, "kept", modelCtx.Value(valueKey{}))
				want, _ := worker.Deadline()
				if earlier, ok := business.Deadline(); ok && earlier.Before(want) {
					want = earlier
				}
				deadline, ok := modelCtx.Deadline()
				require.True(t, ok)
				require.True(t, deadline.Equal(want))
			}

			switch tc.stop {
			case "worker cancel", "worker deadline":
				stopWorker()
			case "business cancel", "earlier business deadline":
				stopBusiness()
			}
			select {
			case got := <-result:
				require.ErrorIs(t, got.err, context.Canceled)
				require.Empty(t, got.summary)
				require.Empty(t, sess.State[lastIncludedEventIDKey], "canceled recovery must not publish an in-memory checkpoint")
			case <-watchdog.C:
				t.Fatal("summary kept waiting after cancellation")
			}
			select {
			case <-modelCtx.Done():
			default:
				t.Fatal("abandoned model work still has a live context")
			}
		})
	}
}

func TestRecoveryHookLinkedContextReturnsDeadlineExceeded(t *testing.T) {
	for _, tc := range []struct {
		name             string
		worker, business time.Duration
	}{
		{name: "worker deadline", worker: 10 * time.Millisecond, business: time.Hour},
		{name: "earlier business deadline", worker: time.Hour, business: 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := &recoveryHookScope{}
			t.Cleanup(scope.close)
			worker, stopWorker := context.WithTimeout(context.WithValue(context.Background(), recoveryHookScopeKey{}, scope), tc.worker)
			defer stopWorker()
			business, stopBusiness := context.WithTimeout(context.Background(), tc.business)
			defer stopBusiness()

			linked := inheritRecoveryHookLifetime(business, worker)
			// Dispatch is not involved here; already being past the earlier
			// deadline when this assertion runs is fine.
			select {
			case <-linked.Done():
				require.ErrorIs(t, linked.Err(), context.DeadlineExceeded)
			case <-time.After(2 * time.Second):
				t.Fatal("the linked context did not observe the earlier deadline")
			}
		})
	}
}
