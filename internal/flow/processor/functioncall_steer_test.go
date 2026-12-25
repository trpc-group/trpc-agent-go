//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type trackerHandoffDeadlineCtx struct {
	context.Context
	onDeadline func()
	fired      atomic.Bool
}

func (c *trackerHandoffDeadlineCtx) Deadline() (time.Time, bool) {
	if c.onDeadline != nil && c.fired.CompareAndSwap(false, true) {
		c.onDeadline()
	}
	return c.Context.Deadline()
}

func TestEmitFunctionResponseEventAndWait_TrackerClearHandoff(t *testing.T) {
	cases := []struct {
		name           string
		ctxMode        string // "expired", "canceled", "live"
		clearPhase     string // "before", "closed", "during"
		wantFallback   int32
		wantErrTarget  error
	}{
		{
			name:          "cleared-before-entry-on-deadline",
			ctxMode:       "expired",
			clearPhase:    "before",
			wantFallback:  1,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
		{
			name:          "closed-not-cleared-on-deadline",
			ctxMode:       "expired",
			clearPhase:    "closed",
			wantFallback:  1,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
		{
			name:          "cleared-during-timeout-calc-on-deadline",
			ctxMode:       "expired",
			clearPhase:    "during",
			wantFallback:  1,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
		{
			name:          "cleared-during-timeout-calc-on-explicit-cancel",
			ctxMode:       "canceled",
			clearPhase:    "during",
			wantFallback:  0,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
		{
			name:          "cleared-during-timeout-calc-while-run-live",
			ctxMode:       "live",
			clearPhase:    "during",
			wantFallback:  0,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := agent.NewInvocation(
				agent.WithInvocationID("inv-handoff"),
			)
			inv.AgentName = "assistant"
			steer.Attach(inv, steer.NewQueue())
			steer.EnableInterrupt(inv)
			tracker := receipt.NewTracker()
			receipt.Attach(inv, tracker)

			var fallbackCalls atomic.Int32
			appender.Attach(inv, func(ctx context.Context, evt *event.Event) error {
				require.True(t, appender.IsActiveDispatch(ctx), "fallback must dispatch with active policy")
				fallbackCalls.Add(1)
				return nil
			})

			var baseCtx context.Context
			var cancel context.CancelFunc
			switch tc.ctxMode {
			case "expired":
				baseCtx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			case "canceled":
				baseCtx, cancel = context.WithTimeout(context.Background(), time.Minute)
				cancel()
			case "live":
				baseCtx, cancel = context.WithTimeout(context.Background(), time.Minute)
			default:
				t.Fatalf("unknown ctxMode %q", tc.ctxMode)
			}
			defer cancel()

			runCtx := appender.WithActiveFallback(baseCtx, inv)
			switch tc.clearPhase {
			case "before":
				receipt.Clear(inv)
			case "closed":
				receipt.Close(inv, receipt.ErrTrackerClosed)
			case "during":
				runCtx = &trackerHandoffDeadlineCtx{
					Context: runCtx,
					onDeadline: func() {
						receipt.Clear(inv)
					},
				}
			default:
				t.Fatalf("unknown clearPhase %q", tc.clearPhase)
			}

			evt := event.NewResponseEvent(
				inv.InvocationID,
				inv.AgentName,
				&model.Response{
					Done: false,
					Choices: []model.Choice{{
						Index: 0,
						Message: model.Message{
							Role:     model.RoleTool,
							ToolID:   "call-1",
							ToolName: "work",
							Content:  `{"ok":true}`,
						},
					}},
				},
			)
			ch := make(chan *event.Event, 1)
			got, err := emitFunctionResponseEventAndWait(runCtx, inv, ch, evt)
			require.Nil(t, got)
			require.ErrorIs(t, err, tc.wantErrTarget)
			require.Equal(t, tc.wantFallback, fallbackCalls.Load())
		})
	}
}
