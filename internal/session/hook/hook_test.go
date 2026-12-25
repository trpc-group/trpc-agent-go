//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package hook

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestRunAppendEventHooks(t *testing.T) {
	t.Run("empty hooks calls final", func(t *testing.T) {
		called := false
		ctx := &session.AppendEventContext{Context: context.Background()}
		final := func(c *session.AppendEventContext, next func() error) error {
			called = true
			return nil
		}
		err := RunAppendEventHooks(nil, ctx, final)
		assert.NoError(t, err)
		assert.True(t, called)
	})

	t.Run("hooks execute in order", func(t *testing.T) {
		order := []string{}
		hooks := []session.AppendEventHook{
			func(ctx *session.AppendEventContext, next func() error) error {
				order = append(order, "before1")
				err := next()
				order = append(order, "after1")
				return err
			},
			func(ctx *session.AppendEventContext, next func() error) error {
				order = append(order, "before2")
				err := next()
				order = append(order, "after2")
				return err
			},
		}

		ctx := &session.AppendEventContext{Context: context.Background()}
		final := func(c *session.AppendEventContext, next func() error) error {
			order = append(order, "final")
			return nil
		}
		err := RunAppendEventHooks(hooks, ctx, final)

		assert.NoError(t, err)
		assert.Equal(t, []string{"before1", "before2", "final", "after2", "after1"}, order)
	})

	t.Run("hook can abort by not calling next", func(t *testing.T) {
		finalCalled := false
		hooks := []session.AppendEventHook{
			func(ctx *session.AppendEventContext, next func() error) error {
				return nil // skip next()
			},
		}

		ctx := &session.AppendEventContext{Context: context.Background()}
		final := func(c *session.AppendEventContext, next func() error) error {
			finalCalled = true
			return nil
		}
		err := RunAppendEventHooks(hooks, ctx, final)

		assert.NoError(t, err)
		assert.False(t, finalCalled)
	})

	t.Run("hook can return error", func(t *testing.T) {
		testErr := errors.New("test error")
		hooks := []session.AppendEventHook{
			func(ctx *session.AppendEventContext, next func() error) error {
				return testErr
			},
		}

		ctx := &session.AppendEventContext{Context: context.Background()}
		final := func(c *session.AppendEventContext, next func() error) error {
			return nil
		}
		err := RunAppendEventHooks(hooks, ctx, final)

		assert.Equal(t, testErr, err)
	})

	t.Run("hook can modify event", func(t *testing.T) {
		hooks := []session.AppendEventHook{
			func(ctx *session.AppendEventContext, next func() error) error {
				ctx.Event.Author = "modified"
				return next()
			},
		}

		e := event.New("inv1", "original")
		ctx := &session.AppendEventContext{
			Context: context.Background(),
			Event:   e,
		}
		final := func(c *session.AppendEventContext, next func() error) error {
			return nil
		}
		err := RunAppendEventHooks(hooks, ctx, final)

		assert.NoError(t, err)
		assert.Equal(t, "modified", ctx.Event.Author)
	})

	t.Run("nil final function with empty hooks", func(t *testing.T) {
		ctx := &session.AppendEventContext{Context: context.Background()}
		err := RunAppendEventHooks(nil, ctx, nil)
		assert.NoError(t, err)
	})

	t.Run("nil final function with hooks", func(t *testing.T) {
		hooks := []session.AppendEventHook{
			func(ctx *session.AppendEventContext, next func() error) error {
				return next()
			},
		}

		ctx := &session.AppendEventContext{Context: context.Background()}
		err := RunAppendEventHooks(hooks, ctx, nil)
		assert.NoError(t, err)
	})

	t.Run("error propagates from final", func(t *testing.T) {
		testErr := errors.New("final error")
		hooks := []session.AppendEventHook{
			func(ctx *session.AppendEventContext, next func() error) error {
				return next()
			},
		}

		ctx := &session.AppendEventContext{Context: context.Background()}
		final := func(c *session.AppendEventContext, next func() error) error {
			return testErr
		}
		err := RunAppendEventHooks(hooks, ctx, final)
		assert.Equal(t, testErr, err)
	})
}

func TestRunGetSessionHooks(t *testing.T) {
	t.Run("empty hooks calls final", func(t *testing.T) {
		called := false
		ctx := &session.GetSessionContext{Context: context.Background()}
		final := func(c *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
			called = true
			return session.NewSession("app", "user", "sess"), nil
		}
		sess, err := RunGetSessionHooks(nil, ctx, final)
		assert.NoError(t, err)
		assert.True(t, called)
		assert.NotNil(t, sess)
	})

	t.Run("hooks execute in order", func(t *testing.T) {
		order := []string{}
		hooks := []session.GetSessionHook{
			func(ctx *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
				order = append(order, "before1")
				sess, err := next()
				order = append(order, "after1")
				return sess, err
			},
			func(ctx *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
				order = append(order, "before2")
				sess, err := next()
				order = append(order, "after2")
				return sess, err
			},
		}

		ctx := &session.GetSessionContext{Context: context.Background()}
		final := func(c *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
			order = append(order, "final")
			return session.NewSession("app", "user", "sess"), nil
		}
		_, err := RunGetSessionHooks(hooks, ctx, final)

		assert.NoError(t, err)
		assert.Equal(t, []string{"before1", "before2", "final", "after2", "after1"}, order)
	})

	t.Run("hook can modify session after next", func(t *testing.T) {
		hooks := []session.GetSessionHook{
			func(ctx *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
				sess, err := next()
				if err != nil {
					return nil, err
				}
				if sess != nil {
					sess.State["modified"] = []byte("true")
				}
				return sess, nil
			},
		}

		ctx := &session.GetSessionContext{Context: context.Background()}
		final := func(c *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
			return session.NewSession("app", "user", "sess"), nil
		}
		sess, err := RunGetSessionHooks(hooks, ctx, final)

		assert.NoError(t, err)
		assert.Equal(t, []byte("true"), sess.State["modified"])
	})

	t.Run("hook can return error", func(t *testing.T) {
		testErr := errors.New("get session error")
		hooks := []session.GetSessionHook{
			func(ctx *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
				return nil, testErr
			},
		}

		ctx := &session.GetSessionContext{Context: context.Background()}
		final := func(c *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
			return session.NewSession("app", "user", "sess"), nil
		}
		sess, err := RunGetSessionHooks(hooks, ctx, final)

		assert.Nil(t, sess)
		assert.Equal(t, testErr, err)
	})

	t.Run("hook can skip next and return nil session", func(t *testing.T) {
		finalCalled := false
		hooks := []session.GetSessionHook{
			func(ctx *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
				return nil, nil // skip next()
			},
		}

		ctx := &session.GetSessionContext{Context: context.Background()}
		final := func(c *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
			finalCalled = true
			return session.NewSession("app", "user", "sess"), nil
		}
		sess, err := RunGetSessionHooks(hooks, ctx, final)

		assert.NoError(t, err)
		assert.Nil(t, sess)
		assert.False(t, finalCalled)
	})

	t.Run("nil final function with empty hooks", func(t *testing.T) {
		ctx := &session.GetSessionContext{Context: context.Background()}
		sess, err := RunGetSessionHooks(nil, ctx, nil)

		assert.NoError(t, err)
		assert.Nil(t, sess)
	})

	t.Run("nil final function with hooks", func(t *testing.T) {
		hooks := []session.GetSessionHook{
			func(ctx *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
				return next()
			},
		}

		ctx := &session.GetSessionContext{Context: context.Background()}
		sess, err := RunGetSessionHooks(hooks, ctx, nil)

		assert.NoError(t, err)
		assert.Nil(t, sess)
	})
}

func TestAppendAttemptProbe(t *testing.T) {
	makeCtx := func(sess *session.Session, evt *event.Event, probe *AppendAttemptProbe) *session.AppendEventContext {
		return &session.AppendEventContext{
			Context: WithAppendAttemptProbe(context.Background(), probe),
			Session: sess,
			Event:   evt,
			Key:     session.Key{AppName: sess.AppName, UserID: sess.UserID, SessionID: sess.ID},
		}
	}

	t.Run("hook aborts without calling next allows single revoke and blocks late next", func(t *testing.T) {
		sess := session.NewSession("app", "user", "sess")
		evt := event.New("inv", "agent")
		probe := NewAppendAttemptProbe(sess, evt)
		var savedNext func() error
		var finalCalls atomic.Int32
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				savedNext = next
				return context.DeadlineExceeded
			},
		}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, probe.Observed())
		require.False(t, probe.EnteredFinal())
		require.True(t, probe.TryRevokeAfterAbort())
		require.False(t, probe.TryRevokeAfterAbort(), "revoke is single-shot")

		// Late next() saved by hook must be blocked from entering final.
		require.ErrorIs(t, savedNext(), ErrAppendAttemptRevoked)
		require.Zero(t, finalCalls.Load())
	})

	t.Run("hook replaces context and session before calling next still records entered final", func(t *testing.T) {
		sess := session.NewSession("app", "user", "sess")
		evt := event.New("inv", "agent")
		probe := NewAppendAttemptProbe(sess, evt)
		var finalCalls atomic.Int32
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				c.Context = context.Background()
				c.Session = c.Session.Clone()
				if err := next(); err != nil {
					return err
				}
				return context.DeadlineExceeded
			},
		}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, probe.Observed())
		require.True(t, probe.EnteredFinal())
		require.False(t, probe.TryRevokeAfterAbort())
		require.EqualValues(t, 1, finalCalls.Load())
	})

	t.Run("duplicate next call inside hook is rejected", func(t *testing.T) {
		sess := session.NewSession("app", "user", "sess")
		evt := event.New("inv", "agent")
		probe := NewAppendAttemptProbe(sess, evt)
		var finalCalls atomic.Int32
		var secondErr error
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				require.NoError(t, next())
				secondErr = next()
				return nil
			},
		}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		})
		require.NoError(t, err)
		require.ErrorIs(t, secondErr, ErrAppendAttemptRevoked)
		require.EqualValues(t, 1, finalCalls.Load())
	})

	t.Run("nested append reusing outer context does not bind or trip outer probe", func(t *testing.T) {
		outerSess := session.NewSession("app", "user", "outer")
		outerEvt := event.New("inv", "agent")
		nestedEvt := event.New("inv", "audit")
		probe := NewAppendAttemptProbe(outerSess, outerEvt)
		var nestedFinalCalls, outerFinalCalls atomic.Int32
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				nestedCtx := &session.AppendEventContext{
					Context: c.Context,
					Session: outerSess,
					Event:   nestedEvt,
					Key:     c.Key,
				}
				require.NoError(t, RunAppendEventHooks(nil, nestedCtx, func(*session.AppendEventContext, func() error) error {
					nestedFinalCalls.Add(1)
					return nil
				}))
				return context.DeadlineExceeded
			},
		}, makeCtx(outerSess, outerEvt, probe), func(*session.AppendEventContext, func() error) error {
			outerFinalCalls.Add(1)
			return nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualValues(t, 1, nestedFinalCalls.Load())
		require.Zero(t, outerFinalCalls.Load())
		require.False(t, probe.EnteredFinal())
		require.True(t, probe.TryRevokeAfterAbort())
	})

	t.Run("concurrent late next vs revoke allows at most one winner", func(t *testing.T) {
		for i := 0; i < 100; i++ {
			sess := session.NewSession("app", "user", "sess")
			evt := event.New("inv", "agent")
			probe := NewAppendAttemptProbe(sess, evt)
			var savedNext func() error
			var entered atomic.Int32
			_ = RunAppendEventHooks([]session.AppendEventHook{
				func(c *session.AppendEventContext, next func() error) error {
					savedNext = next
					return context.DeadlineExceeded
				},
			}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
				entered.Add(1)
				return nil
			})
			var revoked atomic.Bool
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_ = savedNext()
			}()
			go func() {
				defer wg.Done()
				revoked.Store(probe.TryRevokeAfterAbort())
			}()
			wg.Wait()
			winners := int(entered.Load())
			if revoked.Load() {
				winners++
			}
			require.Equal(t, 1, winners, "exactly one of final entry or fallback revoke must win")
		}
	})

	t.Run("same-event nested reentry before revoke blocks revoke and deduplicates final", func(t *testing.T) {
		sess := session.NewSession("app", "user", "sess")
		evt := event.New("inv", "agent")
		probe := NewAppendAttemptProbe(sess, evt)
		var finalCalls atomic.Int32
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				nestedCtx := &session.AppendEventContext{
					Context: c.Context,
					Session: c.Session,
					Event:   c.Event,
					Key:     c.Key,
				}
				require.NoError(t, RunAppendEventHooks(nil, nestedCtx, func(*session.AppendEventContext, func() error) error {
					finalCalls.Add(1)
					return nil
				}))
				return context.DeadlineExceeded
			},
		}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualValues(t, 1, finalCalls.Load())
		require.True(t, probe.EnteredFinal())
		require.False(t, probe.TryRevokeAfterAbort())
	})

	t.Run("late same-context reentry after revoke is rejected", func(t *testing.T) {
		sess := session.NewSession("app", "user", "sess")
		evt := event.New("inv", "agent")
		probe := NewAppendAttemptProbe(sess, evt)
		var savedCtx context.Context
		var finalCalls atomic.Int32
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, _ func() error) error {
				savedCtx = c.Context
				return context.DeadlineExceeded
			},
		}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, probe.TryRevokeAfterAbort())
		// Re-entering RunAppendEventHooks with original context and same event (or clone with same ID) must fail.
		cloned := evt.Clone()
		cloned.ID = evt.ID
		reentry := &session.AppendEventContext{
			Context: savedCtx,
			Session: sess,
			Event:   cloned,
			Key:     session.Key{AppName: sess.AppName, UserID: sess.UserID, SessionID: sess.ID},
		}
		require.ErrorIs(t, RunAppendEventHooks(nil, reentry, func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		}), ErrAppendAttemptRevoked)
		require.Zero(t, finalCalls.Load())
		// Different event on the same saved context remains independent.
		other := &session.AppendEventContext{
			Context: savedCtx,
			Session: sess,
			Event:   event.New("inv", "other"),
			Key:     reentry.Key,
		}
		require.NoError(t, RunAppendEventHooks(nil, other, func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		}))
		require.EqualValues(t, 1, finalCalls.Load())
	})

	t.Run("concurrent revoke vs same-ID cloned reentry allows at most one winner", func(t *testing.T) {
		for i := 0; i < 128; i++ {
			sess := session.NewSession("app", "user", "sess")
			evt := event.New("inv", "agent")
			probe := NewAppendAttemptProbe(sess, evt)
			baseArg := makeCtx(sess, evt, probe)
			var delayedNext func() error
			var writes atomic.Int32
			store := func(*session.AppendEventContext, func() error) error {
				writes.Add(1)
				return nil
			}
			require.ErrorIs(t, RunAppendEventHooks([]session.AppendEventHook{
				func(_ *session.AppendEventContext, next func() error) error {
					delayedNext = next
					return context.DeadlineExceeded
				},
			}, baseArg, store), context.DeadlineExceeded)

			cloned := evt.Clone()
			cloned.ID = evt.ID
			reentryArg := *baseArg
			reentryArg.Event = cloned

			start := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				<-start
				done <- RunAppendEventHooks(nil, &reentryArg, store)
			}()
			close(start)
			revoked := probe.TryRevokeAfterAbort()
			reentryErr := <-done
			if revoked {
				require.ErrorIs(t, reentryErr, ErrAppendAttemptRevoked)
				require.Zero(t, writes.Load())
			} else {
				require.NoError(t, reentryErr)
				require.EqualValues(t, 1, writes.Load())
			}
			require.ErrorIs(t, delayedNext(), ErrAppendAttemptRevoked)

			otherArg := *baseArg
			otherArg.Event = event.New("inv", "other")
			require.NoError(t, RunAppendEventHooks(nil, &otherArg, store))
		}
	})

	t.Run("required state key validation runs before EnteredFinal even when outer hook masks error", func(t *testing.T) {
		for _, mode := range []string{"normal", "skip", "rename", "mask-next-error", "passthrough-nonrequired"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				sess := session.NewSession("app", "user", "sess")
				evt := event.New("inv", "agent")
				evt.StateDelta = map[string][]byte{"answer": []byte("ok")}
				probe := NewAppendAttemptProbe(sess, evt)
				if mode != "passthrough-nonrequired" {
					probe.SetRequiredStateKeys("answer")
				}
				var finalCalls atomic.Int32
				var hookFn session.AppendEventHook = func(c *session.AppendEventContext, next func() error) error {
					switch mode {
					case "skip":
						return nil
					case "rename", "mask-next-error", "passthrough-nonrequired":
						replacement := c.Event.Clone()
						replacement.ID = c.Event.ID
						replacement.StateDelta = map[string][]byte{"other": []byte("ok")}
						c.Event = replacement
						if mode == "mask-next-error" {
							err := next()
							require.Error(t, err)
							return nil
						}
					}
					return next()
				}
				err := RunAppendEventHooks([]session.AppendEventHook{hookFn}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
					finalCalls.Add(1)
					return nil
				})
				switch mode {
				case "normal", "passthrough-nonrequired":
					require.NoError(t, err)
					require.True(t, probe.EnteredFinal())
					require.NoError(t, probe.ValidationErr())
					require.EqualValues(t, 1, finalCalls.Load())
				case "skip":
					require.NoError(t, err)
					require.False(t, probe.EnteredFinal())
					require.Zero(t, finalCalls.Load())
				case "rename":
					require.ErrorContains(t, err, "required state key missing")
					require.False(t, probe.EnteredFinal(), "validation failure must not mark EnteredFinal")
					require.Error(t, probe.ValidationErr())
					require.Zero(t, finalCalls.Load())
				case "mask-next-error":
					require.NoError(t, err)
					require.False(t, probe.EnteredFinal(), "validation failure must not mark EnteredFinal")
					require.ErrorContains(t, probe.ValidationErr(), "required state key missing")
					require.Zero(t, finalCalls.Load(), "rejected replacement must never reach storage")
				}
			})
		}
	})

	t.Run("pre-final validator blocks storage before tryEnterFinal", func(t *testing.T) {
		for _, mode := range []string{"pass", "inplace-reject", "copy-reject", "mask-error"} {
			t.Run(mode, func(t *testing.T) {
				sess := session.NewSession("app", "user", "sess-"+mode)
				evt := &event.Event{ID: "evt-" + mode}
				probe := NewAppendAttemptProbe(sess, evt)
				probe.SetPreFinalValidator(func(c *session.AppendEventContext) error {
					if c == nil || c.Session != sess || c.Event == nil || c.Event.ID != "evt-"+mode {
						return errors.New("pre-final identity mismatch")
					}
					return nil
				})
				var finalCalls atomic.Int32
				hookFn := func(c *session.AppendEventContext, next func() error) error {
					switch mode {
					case "inplace-reject":
						c.Event.ID = "mutated"
					case "copy-reject":
						copyEvt := *c.Event
						copyEvt.ID = "mutated-copy"
						c.Event = &copyEvt
					case "mask-error":
						c.Event.ID = "masked"
						err := next()
						require.Error(t, err)
						return nil
					}
					return next()
				}
				err := RunAppendEventHooks([]session.AppendEventHook{hookFn}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
					finalCalls.Add(1)
					return nil
				})
				switch mode {
				case "pass":
					require.NoError(t, err)
					require.True(t, probe.EnteredFinal())
					require.NoError(t, probe.ValidationErr())
					require.EqualValues(t, 1, finalCalls.Load())
				case "inplace-reject", "copy-reject":
					require.ErrorContains(t, err, "pre-final identity mismatch")
					require.False(t, probe.EnteredFinal())
					require.ErrorContains(t, probe.ValidationErr(), "pre-final identity mismatch")
					require.Zero(t, finalCalls.Load())
				case "mask-error":
					require.NoError(t, err)
					require.False(t, probe.EnteredFinal())
					require.ErrorContains(t, probe.ValidationErr(), "pre-final identity mismatch")
					require.Zero(t, finalCalls.Load())
				}
			})
		}
	})
}
