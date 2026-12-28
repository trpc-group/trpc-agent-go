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

	t.Run("hook abort without calling next leaves EnteredFinal false", func(t *testing.T) {
		sess := session.NewSession("app", "user", "sess")
		evt := event.New("inv", "agent")
		probe := NewAppendAttemptProbe(sess, evt)
		var finalCalls atomic.Int32
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				return context.DeadlineExceeded
			},
		}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, probe.Observed())
		require.False(t, probe.EnteredFinal())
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
		require.ErrorIs(t, secondErr, ErrAppendAttemptAlreadyEntered)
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
	})

	t.Run("sticky pre-final validation rejection blocks second next in same hook chain", func(t *testing.T) {
		sess := session.NewSession("app", "user", "sess")
		evt := event.New("inv", "agent")
		probe := NewAppendAttemptProbe(sess, evt)
		probe.SetPreFinalValidator(func(c *session.AppendEventContext) error {
			if c.Event.Author != "agent" {
				return errors.New("bad author")
			}
			return nil
		})
		var finalCalls atomic.Int32
		var firstErr, secondErr error
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				c.Event.Author = "mutated"
				firstErr = next()
				// Restore valid author and call next() again in the same chain:
				// sticky rejection must still block final entry.
				c.Event.Author = "agent"
				secondErr = next()
				return secondErr
			},
		}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
			finalCalls.Add(1)
			return nil
		})
		require.ErrorContains(t, firstErr, "bad author")
		require.ErrorContains(t, secondErr, "bad author")
		require.ErrorContains(t, err, "bad author")
		require.False(t, probe.EnteredFinal())
		require.ErrorContains(t, probe.ValidationErr(), "bad author")
		require.Zero(t, finalCalls.Load())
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

	t.Run("destination triple mismatch on Key or Session is blocked before storage", func(t *testing.T) {
		for _, mode := range []string{"key-session", "key-app", "key-user", "session-id"} {
			t.Run(mode, func(t *testing.T) {
				sess := session.NewSession("app", "user", "sess-a")
				evt := event.New("inv", "agent")
				probe := NewAppendAttemptProbe(sess, evt)
				var finalCalls atomic.Int32
				err := RunAppendEventHooks([]session.AppendEventHook{
					func(c *session.AppendEventContext, next func() error) error {
						switch mode {
						case "key-session":
							c.Key.SessionID = "sess-b"
						case "key-app":
							c.Key.AppName = "other-app"
						case "key-user":
							c.Key.UserID = "other-user"
						case "session-id":
							cloned := c.Session.Clone()
							cloned.ID = "sess-b"
							c.Session = cloned
						}
						return next()
					},
				}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
					finalCalls.Add(1)
					return nil
				})
				require.ErrorContains(t, err, "destination changed before storage")
				require.False(t, probe.EnteredFinal())
				require.ErrorContains(t, probe.ValidationErr(), "destination changed before storage")
				require.Zero(t, finalCalls.Load())
			})
		}
	})

	t.Run("nil probe helpers and missing session or event before storage", func(t *testing.T) {
		var nilProbe *AppendAttemptProbe
		nilProbe.SetRequiredStateKeys("k")
		nilProbe.SetPreFinalValidator(func(*session.AppendEventContext) error { return nil })
		require.Nil(t, nilProbe.ValidationErr())
		require.False(t, nilProbe.EnteredFinal())
		require.False(t, nilProbe.Observed())
		require.NoError(t, nilProbe.validateBeforeFinal(nil))
		require.Nil(t, WithAppendAttemptProbe(nil, NewAppendAttemptProbe(nil, nil)))
		require.Equal(t, context.Background(), WithAppendAttemptProbe(context.Background(), nil))
		require.Nil(t, bindAppendAttemptProbe(nil))
		require.NoError(t, RunAppendEventHooks(nil, nil, nil))

		// Missing target session when targetSess is set.
		sess := session.NewSession("app", "user", "sess")
		evt := event.New("inv", "agent")
		probe := NewAppendAttemptProbe(sess, evt)
		err := RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				c.Session = nil
				return next()
			},
		}, makeCtx(sess, evt, probe), func(*session.AppendEventContext, func() error) error {
			t.Fatal("final should not run")
			return nil
		})
		require.ErrorContains(t, err, "missing target session")
		require.ErrorIs(t, probe.tryEnterFinal(), probe.ValidationErr())

		// Missing event when required state key is set.
		probe2 := NewAppendAttemptProbe(sess, evt)
		probe2.SetRequiredStateKeys("req_key")
		err = RunAppendEventHooks([]session.AppendEventHook{
			func(c *session.AppendEventContext, next func() error) error {
				c.Event = nil
				return next()
			},
		}, makeCtx(sess, evt, probe2), func(*session.AppendEventContext, func() error) error {
			t.Fatal("final should not run")
			return nil
		})
		require.ErrorContains(t, err, "required state key missing")

		// Direct duplicate tryEnterFinal after entered.
		probe3 := NewAppendAttemptProbe(sess, evt)
		require.NoError(t, probe3.tryEnterFinal())
		require.ErrorIs(t, probe3.tryEnterFinal(), ErrAppendAttemptAlreadyEntered)
	})
}
