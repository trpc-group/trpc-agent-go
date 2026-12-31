//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	artifactinmemory "trpc.group/trpc-go/trpc-agent-go/artifact/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/externalization"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/hook"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type awaitReplyUpdateCall struct {
	key   session.Key
	state session.StateMap
}

type awaitReplySessionService struct {
	*mockSessionService
	updateCalls []awaitReplyUpdateCall
	updateErr   error
}

func (s *awaitReplySessionService) UpdateSessionState(
	ctx context.Context,
	key session.Key,
	state session.StateMap,
) error {
	s.updateCalls = append(
		s.updateCalls,
		awaitReplyUpdateCall{key: key, state: state},
	)
	return s.updateErr
}

type awaitReplyTrackingAgent struct {
	name      string
	subAgents []agent.Agent
	markAwait bool
	calls     int
}

func (a *awaitReplyTrackingAgent) Info() agent.Info {
	return agent.Info{Name: a.name}
}

func (a *awaitReplyTrackingAgent) SubAgents() []agent.Agent {
	return a.subAgents
}

func (a *awaitReplyTrackingAgent) FindSubAgent(name string) agent.Agent {
	for _, sub := range a.subAgents {
		if sub != nil && sub.Info().Name == name {
			return sub
		}
	}
	return nil
}

func (a *awaitReplyTrackingAgent) Tools() []tool.Tool {
	return nil
}

func (a *awaitReplyTrackingAgent) Run(
	ctx context.Context,
	inv *agent.Invocation,
) (<-chan *event.Event, error) {
	a.calls++
	ch := make(chan *event.Event, 1)
	go func() {
		defer close(ch)
		if a.markAwait {
			_ = agent.MarkAwaitingUserReply(inv)
		}
		_ = agent.EmitEvent(
			ctx,
			inv,
			ch,
			event.NewResponseEvent(
				inv.InvocationID,
				a.name,
				&model.Response{
					Done: true,
					Choices: []model.Choice{{
						Index: 0,
						Message: model.Message{
							Role:    model.RoleAssistant,
							Content: a.name,
						},
					}},
				},
			),
		)
	}()
	return ch, nil
}

func TestRunner_Run_AwaitUserReplyRoutingConsumesRoute(t *testing.T) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	}
	state, err := (agent.AwaitUserReplyRoute{
		AgentName: "child",
	}).State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)

	parent := &awaitReplyTrackingAgent{name: "parent"}
	child := &awaitReplyTrackingAgent{name: "child"}
	r := NewRunner(
		"app",
		parent,
		WithSessionService(svc),
		WithAgent("child", child),
		WithAwaitUserReplyRouting(true),
	)

	eventCh, err := r.Run(
		ctx,
		key.UserID,
		key.SessionID,
		model.NewUserMessage("follow up"),
		agent.WithRequestID("req-await-consume"),
	)
	require.NoError(t, err)
	for range eventCh {
	}

	require.Equal(t, 0, parent.calls)
	require.Equal(t, 1, child.calls)

	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	_, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestRunner_Run_AwaitUserReplyRoutingRestoresBeforePersistenceErrors(t *testing.T) {
	ctx := context.Background()
	route := agent.AwaitUserReplyRoute{AgentName: "child", LookupPath: "parent/child"}
	rewriteErr := errors.New("rewrite failed")
	cases := []struct {
		name    string
		opt     agent.RunOption
		wantErr error
	}{
		{
			name:    "agent selection",
			opt:     agent.WithSkillLoads(skill.LoadRequest{Name: "review"}),
			wantErr: agent.ErrSkillLoadingUnsupported,
		},
		{
			name: "message rewrite",
			opt: agent.WithUserMessageRewriter(func(
				context.Context, *agent.UserMessageRewriteArgs,
			) ([]model.Message, error) {
				return nil, rewriteErr
			}),
			wantErr: rewriteErr,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := session.Key{AppName: "app", UserID: "user", SessionID: tc.name}
			state, err := route.State()
			require.NoError(t, err)
			svc := sessioninmemory.NewSessionService()
			_, err = svc.CreateSession(ctx, key, state)
			require.NoError(t, err)
			child := &awaitReplyTrackingAgent{name: "child"}
			parent := &awaitReplyTrackingAgent{name: "parent", subAgents: []agent.Agent{child}}
			r := NewRunner(
				key.AppName,
				parent,
				WithSessionService(svc),
				WithAwaitUserReplyRouting(true),
			)
			t.Cleanup(func() { require.NoError(t, r.Close()) })

			reply := model.NewUserMessage("reply")
			events, err := r.Run(ctx, key.UserID, key.SessionID, reply, tc.opt)
			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, events)
			sess, err := svc.GetSession(ctx, key)
			require.NoError(t, err)
			pending, ok, err := agent.PendingAwaitUserReplyRoute(sess)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, route, pending)

			events, err = r.Run(ctx, key.UserID, key.SessionID, reply)
			require.NoError(t, err)
			for range events {
			}
			require.Equal(t, 1, child.calls)
			require.Zero(t, parent.calls)
		})
	}
}

func TestRunner_Run_AwaitUserReplyRoutingRestoresAfterTurnSessionResolutionFailure(t *testing.T) {
	ctx := context.Background()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "resolve-failure"}
	memberKey := key
	memberKey.SessionID = "member"
	route := agent.AwaitUserReplyRoute{AgentName: "child", LookupPath: "parent/child"}
	state, err := route.State()
	require.NoError(t, err)
	var failMemberRead bool
	svc := sessioninmemory.NewSessionService(sessioninmemory.WithGetSessionHook(
		func(c *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
			if failMemberRead && c.Key == memberKey {
				return nil, errors.New("member session unavailable")
			}
			return next()
		},
	))
	root, err := svc.CreateSession(ctx, key, state)
	require.NoError(t, err)
	member, err := svc.CreateSession(ctx, memberKey, nil)
	require.NoError(t, err)
	turnState, err := sessionroute.CurrentTurnRouteState("child", "member", root, member)
	require.NoError(t, err)
	require.NoError(t, svc.UpdateSessionState(ctx, key, turnState))
	failMemberRead = true

	memberAgent := &awaitReplyTrackingAgent{name: "member"}
	child := &awaitReplyTrackingAgent{name: "child", subAgents: []agent.Agent{memberAgent}}
	parent := &awaitReplyTrackingAgent{name: "parent", subAgents: []agent.Agent{child}}
	r := NewRunner(key.AppName, parent, WithSessionService(svc), WithAwaitUserReplyRouting(true))
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	events, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("reply"))
	require.ErrorContains(t, err, "member session unavailable")
	require.Nil(t, events)
	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	pending, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, route, pending)
}

func TestRunner_Run_AwaitUserReplyRoutingRetriesFailedAppend(t *testing.T) {
	ctx := context.Background()
	appendErr := errors.New("temporary append failure")
	failNext := true
	svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(
		func(_ *session.AppendEventContext, next func() error) error {
			if failNext {
				failNext = false
				return appendErr
			}
			return next()
		},
	))
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	route := agent.AwaitUserReplyRoute{AgentName: "child", LookupPath: "parent/child"}
	state, err := route.State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)
	child := &awaitReplyTrackingAgent{name: "child"}
	parent := &awaitReplyTrackingAgent{name: "parent", subAgents: []agent.Agent{child}}
	r := NewRunner(key.AppName, parent, WithSessionService(svc), WithAwaitUserReplyRouting(true))
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	reply := model.NewUserMessage("follow up")
	request := agent.WithRequestID("retry-reply")
	events, err := r.Run(ctx, key.UserID, key.SessionID, reply, request)
	require.ErrorIs(t, err, appendErr)
	require.Nil(t, events)
	require.Zero(t, parent.calls)
	require.Zero(t, child.calls)
	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	pending, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, route, pending)

	events, err = r.Run(ctx, key.UserID, key.SessionID, reply, request)
	require.NoError(t, err)
	for range events {
	}
	require.Equal(t, 1, child.calls)
	require.Zero(t, parent.calls)

	events, err = r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("next turn"))
	require.NoError(t, err)
	for range events {
	}
	require.Equal(t, 1, child.calls)
	require.Equal(t, 1, parent.calls)
}

func TestRunner_Run_AwaitUserReplyRoutingAppendHooks(t *testing.T) {
	ctx := context.Background()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	appendErr := errors.New("hook failed")
	reply := model.NewUserMessage("reply")
	rewrite := agent.WithUserMessageRewriter(func(
		context.Context, *agent.UserMessageRewriteArgs,
	) ([]model.Message, error) {
		return []model.Message{model.NewUserMessage("first"), reply}, nil
	})
	for _, tc := range []struct {
		name        string
		opts        []agent.RunOption
		skipFirst   bool
		clone       bool
		partial     bool
		wantEvents  int
		wantPending bool
	}{
		{name: "error after saving reply", wantEvents: 1},
		{name: "error after saving cloned reply", clone: true, wantEvents: 1},
		{name: "error after saving cloned rewritten input", clone: true, opts: []agent.RunOption{rewrite}, wantEvents: 1},
		{name: "error after saving rewritten input", opts: []agent.RunOption{rewrite}, wantEvents: 1},
		{name: "skip first then fail", opts: []agent.RunOption{rewrite}, skipFirst: true, wantPending: true},
		{
			name:        "filtered partial event is not accepted",
			partial:     true,
			wantPending: true,
		},
		{
			name:       "error after saving only seed history",
			opts:       []agent.RunOption{agent.WithMessages([]model.Message{model.NewUserMessage("old")})},
			wantEvents: 1, wantPending: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(
				func(c *session.AppendEventContext, next func() error) error {
					calls++
					if tc.skipFirst {
						if calls == 1 {
							return nil
						}
						return appendErr
					}
					if tc.clone {
						c.Event = c.Event.Clone()
					}
					if tc.partial {
						c.Event.IsPartial = true
					}
					require.NoError(t, next())
					return appendErr
				},
			))
			state, err := (agent.AwaitUserReplyRoute{AgentName: "child"}).State()
			require.NoError(t, err)
			_, err = svc.CreateSession(ctx, key, state)
			require.NoError(t, err)
			child := &awaitReplyTrackingAgent{name: "child"}
			r := NewRunner(key.AppName, child, WithSessionService(svc), WithAwaitUserReplyRouting(true))
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			events, err := r.Run(ctx, key.UserID, key.SessionID, reply, tc.opts...)
			require.ErrorIs(t, err, appendErr)
			require.Nil(t, events)
			require.Zero(t, child.calls)
			sess, err := svc.GetSession(ctx, key)
			require.NoError(t, err)
			require.Equal(t, tc.wantEvents, sess.GetEventCount())
			_, pending, err := agent.PendingAwaitUserReplyRoute(sess)
			require.NoError(t, err)
			require.Equal(t, tc.wantPending, pending)
		})
	}
}

type queuedReplyService struct {
	session.Service
	queued    *event.Event
	appendErr error
}

func (s *queuedReplyService) AppendEvent(
	ctx context.Context, sess *session.Session, evt *event.Event, opts ...session.Option,
) error {
	c := &session.AppendEventContext{Context: ctx, Session: sess, Event: evt, Key: keyFromSession(sess)}
	hooks := []session.AppendEventHook{func(c *session.AppendEventContext, next func() error) error {
		c.Event = c.Event.Clone()
		if err := next(); err != nil {
			return err
		}
		return s.appendErr
	}}
	return hook.RunAppendEventHooks(hooks, c, func(c *session.AppendEventContext, _ func() error) error {
		c.Session.UpdateUserSession(c.Event, opts...)
		s.queued = c.Event
		return nil
	})
}

func TestRunner_Run_AwaitUserReplyRoutingQueuedAppend(t *testing.T) {
	ctx := context.Background()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	svc := &queuedReplyService{Service: sessioninmemory.NewSessionService(), appendErr: errors.New("after enqueue")}
	state, err := (agent.AwaitUserReplyRoute{AgentName: "child"}).State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)
	child := &awaitReplyTrackingAgent{name: "child"}
	r := NewRunner(key.AppName, child, WithSessionService(svc), WithAwaitUserReplyRouting(true))
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	events, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("reply"))
	require.ErrorIs(t, err, svc.appendErr)
	require.Nil(t, events)
	require.Zero(t, child.calls)
	// Complete the queued write only after the recovery decision.
	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Zero(t, sess.GetEventCount())
	require.NotNil(t, svc.queued)
	require.NoError(t, svc.Service.AppendEvent(ctx, sess, svc.queued))
	sess, err = svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Equal(t, 1, sess.GetEventCount())
	_, pending, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.False(t, pending)
}

func TestRunner_Run_AwaitUserReplyRoutingAppendFailureBoundaries(t *testing.T) {
	ctx := context.Background()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	appendErr := errors.New("append failed")
	readErr := errors.New("session unavailable")
	for _, tc := range []struct {
		name         string
		partialWrite bool
		newRoute     bool
		afterRead    bool
		failRestore  bool
		member       bool
		wrapped      bool
		baseOnly     bool
		cancelOnRead bool
	}{
		{name: "request cancelled during recovery", cancelOnRead: true},
		{name: "wrapped service without conditional updates", wrapped: true, baseOnly: true},
		{name: "already appended part of the reply", partialWrite: true},
		{name: "another turn set a route", newRoute: true},
		{name: "another turn set a route after the recovery read", afterRead: true},
		{name: "another turn set a route after the recovery read through externalization", afterRead: true, wrapped: true},
		{name: "restore failed", failRestore: true},
		{name: "member append failed before storing", member: true},
		{name: "member stored part of the reply", member: true, partialWrite: true},
		{name: "root unavailable after member append failed", member: true, failRestore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requestCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			turnKey := key
			if tc.member {
				turnKey.SessionID = "member-session"
			}
			var svc *sessioninmemory.SessionService
			var failed bool
			svc = sessioninmemory.NewSessionService(
				sessioninmemory.WithAppendEventHook(func(
					c *session.AppendEventContext, next func() error,
				) error {
					require.Equal(t, turnKey, c.Key)
					if tc.partialWrite && c.Session.GetEventCount() == 0 {
						return next()
					}
					if tc.newRoute {
						state, err := (agent.AwaitUserReplyRoute{AgentName: "other"}).State()
						require.NoError(t, err)
						require.NoError(t, svc.UpdateSessionState(ctx, key, state))
					}
					failed = true
					return appendErr
				}),
				sessioninmemory.WithGetSessionHook(func(
					c *session.GetSessionContext, next func() (*session.Session, error),
				) (*session.Session, error) {
					if failed && tc.cancelOnRead {
						failed = false
						cancel()
						require.NoError(t, c.Context.Err())
						_, bounded := c.Context.Deadline()
						require.True(t, bounded)
					}
					if failed && tc.failRestore && c.Key == key {
						return nil, readErr
					}
					snapshot, err := next()
					if failed && tc.afterRead {
						failed = false
						state, err := (agent.AwaitUserReplyRoute{AgentName: "other"}).State()
						require.NoError(t, err)
						require.NoError(t, svc.UpdateSessionState(ctx, key, state))
					}
					return snapshot, err
				}),
			)
			state, err := (agent.AwaitUserReplyRoute{AgentName: "child"}).State()
			require.NoError(t, err)
			root, err := svc.CreateSession(ctx, key, state)
			require.NoError(t, err)
			child := &awaitReplyTrackingAgent{name: "child"}
			if tc.member {
				member, err := svc.CreateSession(ctx, turnKey, nil)
				require.NoError(t, err)
				child.subAgents = []agent.Agent{&awaitReplyTrackingAgent{name: "member"}}
				routing, err := sessionroute.CurrentTurnRouteState("child", "member", root, member)
				require.NoError(t, err)
				require.NoError(t, svc.UpdateSessionState(ctx, key, routing))
			}
			var sessionSvc session.Service = svc
			if tc.baseOnly {
				sessionSvc = struct{ session.Service }{svc}
			}
			if tc.wrapped {
				sessionSvc = externalization.Wrap(
					sessionSvc,
					artifactinmemory.NewService(),
					externalization.Config{Enabled: true},
				)
			}
			r := NewRunner(key.AppName, child, WithSessionService(sessionSvc), WithAwaitUserReplyRouting(true))
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			rewrite := agent.WithUserMessageRewriter(func(
				context.Context, *agent.UserMessageRewriteArgs,
			) ([]model.Message, error) {
				return []model.Message{model.NewUserMessage("first"), model.NewUserMessage("second")}, nil
			})
			events, err := r.Run(requestCtx, key.UserID, key.SessionID, model.NewUserMessage("reply"), rewrite)
			if tc.cancelOnRead {
				require.ErrorIs(t, requestCtx.Err(), context.Canceled)
			}
			require.ErrorIs(t, err, appendErr)
			require.Nil(t, events)
			require.Zero(t, child.calls)
			if tc.failRestore {
				require.ErrorIs(t, err, readErr)
				return
			}
			sess, err := svc.GetSession(ctx, key)
			require.NoError(t, err)
			pending, ok, err := agent.PendingAwaitUserReplyRoute(sess)
			require.NoError(t, err)
			switch {
			case tc.newRoute || tc.afterRead:
				require.True(t, ok)
				require.Equal(t, "other", pending.AgentName)
			case tc.partialWrite:
				turn, err := svc.GetSession(ctx, turnKey)
				require.NoError(t, err)
				require.Equal(t, 1, turn.GetEventCount())
				require.False(t, ok)
			default:
				require.True(t, ok)
				require.Equal(t, "child", pending.AgentName)
			}
		})
	}
}

func TestRunner_Run_AwaitUserReplyRoutingDisabledByDefault(t *testing.T) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess-disabled",
	}
	state, err := (agent.AwaitUserReplyRoute{
		AgentName: "child",
	}).State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)

	parent := &awaitReplyTrackingAgent{name: "parent"}
	child := &awaitReplyTrackingAgent{name: "child"}
	r := NewRunner(
		"app",
		parent,
		WithSessionService(svc),
		WithAgent("child", child),
	)

	eventCh, err := r.Run(
		ctx,
		key.UserID,
		key.SessionID,
		model.NewUserMessage("follow up"),
		agent.WithRequestID("req-await-disabled"),
	)
	require.NoError(t, err)
	for range eventCh {
	}

	require.Equal(t, 1, parent.calls)
	require.Equal(t, 0, child.calls)

	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	route, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "child", route.AgentName)
}

func TestRunner_Run_AwaitUserReplyRoutingExplicitAgentWins(t *testing.T) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess-explicit",
	}
	state, err := (agent.AwaitUserReplyRoute{
		AgentName: "child",
	}).State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)

	parent := &awaitReplyTrackingAgent{name: "parent"}
	child := &awaitReplyTrackingAgent{name: "child"}
	r := NewRunner(
		"app",
		parent,
		WithSessionService(svc),
		WithAgent("child", child),
		WithAwaitUserReplyRouting(true),
	)

	eventCh, err := r.Run(
		ctx,
		key.UserID,
		key.SessionID,
		model.NewUserMessage("follow up"),
		agent.WithRequestID("req-await-explicit"),
		agent.WithAgentByName("parent"),
	)
	require.NoError(t, err)
	for range eventCh {
	}

	require.Equal(t, 1, parent.calls)
	require.Equal(t, 0, child.calls)

	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	_, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestRunner_Run_AwaitUserReplyRoutingFallsBackWhenMissing(t *testing.T) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess-missing",
	}
	state, err := (agent.AwaitUserReplyRoute{
		AgentName: "missing",
	}).State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)

	parent := &awaitReplyTrackingAgent{name: "parent"}
	r := NewRunner(
		"app",
		parent,
		WithSessionService(svc),
		WithAwaitUserReplyRouting(true),
	)

	eventCh, err := r.Run(
		ctx,
		key.UserID,
		key.SessionID,
		model.NewUserMessage("follow up"),
		agent.WithRequestID("req-await-missing"),
	)
	require.NoError(t, err)
	for range eventCh {
	}

	require.Equal(t, 1, parent.calls)

	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	_, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestRunner_Run_AwaitUserReplyRoutingResolvesNestedPath(t *testing.T) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess-nested",
	}
	state, err := (agent.AwaitUserReplyRoute{
		AgentName:  "child",
		LookupPath: "parent/child",
	}).State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)

	nestedChild := &awaitReplyTrackingAgent{name: "child"}
	parent := &awaitReplyTrackingAgent{
		name:      "parent",
		subAgents: []agent.Agent{nestedChild},
	}
	topLevelChild := &awaitReplyTrackingAgent{name: "child"}
	r := NewRunner(
		"app",
		parent,
		WithSessionService(svc),
		WithAgent("child", topLevelChild),
		WithAwaitUserReplyRouting(true),
	)

	eventCh, err := r.Run(
		ctx,
		key.UserID,
		key.SessionID,
		model.NewUserMessage("follow up"),
		agent.WithRequestID("req-await-nested"),
	)
	require.NoError(t, err)
	for range eventCh {
	}

	require.Equal(t, 0, parent.calls)
	require.Equal(t, 1, nestedChild.calls)
	require.Equal(t, 0, topLevelChild.calls)
}

func TestRunner_Run_AwaitUserReplyRoutingPreservesNestedPathOnRepeatedAwait(
	t *testing.T,
) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess-nested-repeat",
	}
	state, err := (agent.AwaitUserReplyRoute{
		AgentName:  "child",
		LookupPath: "parent/child",
	}).State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)

	child := &awaitReplyTrackingAgent{
		name:      "child",
		markAwait: true,
	}
	parent := &awaitReplyTrackingAgent{
		name:      "parent",
		subAgents: []agent.Agent{child},
	}
	r := NewRunner(
		"app",
		parent,
		WithSessionService(svc),
		WithAwaitUserReplyRouting(true),
	)

	eventCh, err := r.Run(
		ctx,
		key.UserID,
		key.SessionID,
		model.NewUserMessage("follow up"),
		agent.WithRequestID("req-await-nested-repeat"),
	)
	require.NoError(t, err)
	for range eventCh {
	}

	require.Equal(t, 0, parent.calls)
	require.Equal(t, 1, child.calls)

	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	route, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "child", route.AgentName)
	require.Equal(t, "parent/child", route.LookupPath)
}

func TestRunner_Run_AwaitUserReplyRoutingPersistsFactoryLookupPath(
	t *testing.T,
) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	r := NewRunnerWithAgentFactory(
		"app",
		"coordinator",
		func(
			_ context.Context,
			_ agent.RunOptions,
		) (agent.Agent, error) {
			return &awaitReplyTrackingAgent{
				name:      "runtime-root",
				markAwait: true,
			}, nil
		},
		WithSessionService(svc),
		WithAwaitUserReplyRouting(true),
	)

	eventCh, err := r.Run(
		ctx,
		"user",
		"sess-factory-root",
		model.NewUserMessage("first turn"),
		agent.WithRequestID("req-await-factory-root"),
	)
	require.NoError(t, err)
	for range eventCh {
	}

	sess, err := svc.GetSession(ctx, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess-factory-root",
	})
	require.NoError(t, err)
	route, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "runtime-root", route.AgentName)
	require.Equal(t, "coordinator", route.LookupPath)
}

func TestRunner_Run_AwaitUserReplyRoutingResolvesFactorySubAgentPath(
	t *testing.T,
) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess-factory-nested",
	}
	state, err := (agent.AwaitUserReplyRoute{
		AgentName:  "child",
		LookupPath: "coordinator/child",
	}).State()
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, key, state)
	require.NoError(t, err)

	child := &awaitReplyTrackingAgent{name: "child"}
	factoryCalls := 0
	r := NewRunnerWithAgentFactory(
		"app",
		"coordinator",
		func(
			_ context.Context,
			_ agent.RunOptions,
		) (agent.Agent, error) {
			factoryCalls++
			return &awaitReplyTrackingAgent{
				name:      "runtime-root",
				subAgents: []agent.Agent{child},
			}, nil
		},
		WithSessionService(svc),
		WithAwaitUserReplyRouting(true),
	)

	eventCh, err := r.Run(
		ctx,
		key.UserID,
		key.SessionID,
		model.NewUserMessage("follow up"),
		agent.WithRequestID("req-await-factory-nested"),
	)
	require.NoError(t, err)
	for range eventCh {
	}

	require.Equal(t, 1, factoryCalls)
	require.Equal(t, 1, child.calls)
}

func TestRunner_ResolveAwaitUserReplyRoute_ReturnsRawAgent(t *testing.T) {
	child := &awaitReplyTrackingAgent{name: "child"}
	parent := &awaitReplyTrackingAgent{
		name:      "parent",
		subAgents: []agent.Agent{child},
	}
	r := &runner{
		agents:         map[string]agent.Agent{"parent": parent},
		agentFactories: map[string]AgentFactory{},
	}

	got, rootName, ok, err := r.resolveAwaitUserReplyRoute(
		context.Background(),
		agent.AwaitUserReplyRoute{
			AgentName:  "child",
			LookupPath: "parent/child",
		},
		agent.RunOptions{},
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "parent", rootName)
	require.Same(t, child, got)
}

func TestRunner_ApplyAwaitUserReplyRoute_EdgeCases(t *testing.T) {
	ctx := context.Background()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	}
	userMessage := model.NewUserMessage("follow up")

	t.Run("disabled", func(t *testing.T) {
		r := &runner{}

		got, rootName, consumedRoute, err := r.applyAwaitUserReplyRoute(
			ctx,
			key,
			nil,
			userMessage,
			agent.RunOptions{},
		)
		require.NoError(t, err)
		require.Empty(t, rootName)
		require.Empty(t, consumedRoute)
		require.Nil(t, got.Agent)
		require.Empty(t, got.AgentByName)
	})

	t.Run("non user message", func(t *testing.T) {
		r := &runner{awaitUserReplyRouting: true}

		got, rootName, consumedRoute, err := r.applyAwaitUserReplyRoute(
			ctx,
			key,
			nil,
			model.Message{Role: model.RoleAssistant},
			agent.RunOptions{},
		)
		require.NoError(t, err)
		require.Empty(t, rootName)
		require.Empty(t, consumedRoute)
		require.Nil(t, got.Agent)
	})

	t.Run("no pending route", func(t *testing.T) {
		r := &runner{awaitUserReplyRouting: true}
		sess := session.NewSession("app", "user", "sess")

		got, rootName, consumedRoute, err := r.applyAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			userMessage,
			agent.RunOptions{},
		)
		require.NoError(t, err)
		require.Empty(t, rootName)
		require.Empty(t, consumedRoute)
		require.Nil(t, got.Agent)
	})

	t.Run("invalid route clear error", func(t *testing.T) {
		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
			updateErr:          errors.New("clear failed"),
		}
		r := &runner{
			awaitUserReplyRouting: true,
			sessionService:        svc,
		}
		sess := session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionState(session.StateMap{
				"__trpc_agent_await_user_reply_route__": []byte("{"),
			}),
		)

		_, _, _, err := r.applyAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			userMessage,
			agent.RunOptions{},
		)
		require.ErrorContains(
			t,
			err,
			"clear invalid await_user_reply route",
		)
	})

	t.Run("invalid route clears state", func(t *testing.T) {
		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
		}
		r := &runner{
			awaitUserReplyRouting: true,
			sessionService:        svc,
		}
		sess := session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionState(session.StateMap{
				"__trpc_agent_await_user_reply_route__": []byte("{"),
			}),
		)

		got, rootName, consumedRoute, err := r.applyAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			userMessage,
			agent.RunOptions{},
		)
		require.NoError(t, err)
		require.Empty(t, rootName)
		require.Empty(t, consumedRoute)
		require.Nil(t, got.Agent)
		require.Len(t, svc.updateCalls, 1)
	})

	t.Run("stale route clear error", func(t *testing.T) {
		state, err := (agent.AwaitUserReplyRoute{
			AgentName: "missing",
		}).State()
		require.NoError(t, err)

		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
			updateErr:          errors.New("clear failed"),
		}
		r := &runner{
			awaitUserReplyRouting: true,
			sessionService:        svc,
		}
		sess := session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionState(state),
		)

		_, _, _, err = r.applyAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			userMessage,
			agent.RunOptions{},
		)
		require.ErrorContains(
			t,
			err,
			"clear stale await_user_reply route",
		)
	})

	t.Run("consume route clear error", func(t *testing.T) {
		state, err := (agent.AwaitUserReplyRoute{
			AgentName:  "root",
			LookupPath: "root",
		}).State()
		require.NoError(t, err)

		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
			updateErr:          errors.New("clear failed"),
		}
		r := &runner{
			awaitUserReplyRouting: true,
			sessionService:        svc,
			agents: map[string]agent.Agent{
				"root": &awaitReplyTrackingAgent{name: "root"},
			},
		}
		sess := session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionState(state),
		)

		_, _, _, err = r.applyAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			userMessage,
			agent.RunOptions{},
		)
		require.ErrorContains(
			t,
			err,
			"consume await_user_reply route",
		)
	})

	t.Run("resolve error", func(t *testing.T) {
		state, err := (agent.AwaitUserReplyRoute{
			AgentName: "child",
		}).State()
		require.NoError(t, err)

		r := &runner{
			awaitUserReplyRouting: true,
			agentFactories: map[string]AgentFactory{
				"child": func(
					context.Context,
					agent.RunOptions,
				) (agent.Agent, error) {
					return nil, errors.New("factory failed")
				},
			},
		}
		sess := session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionState(state),
		)

		_, _, _, err = r.applyAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			userMessage,
			agent.RunOptions{},
		)
		require.ErrorContains(t, err, "factory failed")
	})
}

func TestRunner_ClearOverriddenAwaitUserReplyRoute_EdgeCases(t *testing.T) {
	ctx := context.Background()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	}
	ro := agent.RunOptions{AgentByName: "parent"}

	t.Run("no pending route", func(t *testing.T) {
		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession("app", "user", "sess")

		got, rootName, err := r.clearOverriddenAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			ro,
		)
		require.NoError(t, err)
		require.Empty(t, rootName)
		require.Equal(t, ro.AgentByName, got.AgentByName)
		require.Empty(t, svc.updateCalls)
	})

	t.Run("invalid route clears state", func(t *testing.T) {
		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionState(session.StateMap{
				"__trpc_agent_await_user_reply_route__": []byte("{"),
			}),
		)

		_, _, err := r.clearOverriddenAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			ro,
		)
		require.NoError(t, err)
		require.Len(t, svc.updateCalls, 1)

		_, ok, routeErr := agent.PendingAwaitUserReplyRoute(sess)
		require.NoError(t, routeErr)
		require.False(t, ok)
	})

	t.Run("clear error", func(t *testing.T) {
		state, err := (agent.AwaitUserReplyRoute{
			AgentName: "child",
		}).State()
		require.NoError(t, err)

		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
			updateErr:          errors.New("clear failed"),
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionState(state),
		)

		_, _, err = r.clearOverriddenAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			ro,
		)
		require.ErrorContains(
			t,
			err,
			"clear overridden await_user_reply route",
		)
	})
}

func TestRunner_ClearAwaitUserReplyRoute_EdgeCases(t *testing.T) {
	ctx := context.Background()
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	}

	t.Run("nil runner", func(t *testing.T) {
		var r *runner
		require.NoError(t, r.clearAwaitUserReplyRoute(ctx, key, nil))
	})

	t.Run("nil session service", func(t *testing.T) {
		r := &runner{}
		require.NoError(t, r.clearAwaitUserReplyRoute(ctx, key, nil))
	})

	t.Run("nil session", func(t *testing.T) {
		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
		}
		r := &runner{sessionService: svc}

		err := r.clearAwaitUserReplyRoute(ctx, key, nil)
		require.NoError(t, err)
		require.Len(t, svc.updateCalls, 1)
		require.Equal(t, key, svc.updateCalls[0].key)
	})

	t.Run("updates in memory session", func(t *testing.T) {
		state, err := (agent.AwaitUserReplyRoute{
			AgentName: "child",
		}).State()
		require.NoError(t, err)

		svc := &awaitReplySessionService{
			mockSessionService: &mockSessionService{},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionState(state),
		)

		err = r.clearAwaitUserReplyRoute(ctx, key, sess)
		require.NoError(t, err)
		require.Len(t, svc.updateCalls, 1)

		_, ok, routeErr := agent.PendingAwaitUserReplyRoute(sess)
		require.NoError(t, routeErr)
		require.False(t, ok)
	})
}

func TestRunner_ResolveAwaitUserReplyRoute_EdgeCases(t *testing.T) {
	ctx := context.Background()
	ro := agent.RunOptions{}

	t.Run("nil runner", func(t *testing.T) {
		var r *runner

		got, rootName, ok, err := r.resolveAwaitUserReplyRoute(
			ctx,
			agent.AwaitUserReplyRoute{LookupPath: "root"},
			ro,
		)
		require.NoError(t, err)
		require.False(t, ok)
		require.Empty(t, rootName)
		require.Nil(t, got)
	})

	t.Run("empty path", func(t *testing.T) {
		r := &runner{}

		got, rootName, ok, err := r.resolveAwaitUserReplyRoute(
			ctx,
			agent.AwaitUserReplyRoute{},
			ro,
		)
		require.NoError(t, err)
		require.False(t, ok)
		require.Empty(t, rootName)
		require.Nil(t, got)
	})

	t.Run("missing root", func(t *testing.T) {
		r := &runner{
			agents:         map[string]agent.Agent{},
			agentFactories: map[string]AgentFactory{},
		}

		got, rootName, ok, err := r.resolveAwaitUserReplyRoute(
			ctx,
			agent.AwaitUserReplyRoute{LookupPath: "missing"},
			ro,
		)
		require.NoError(t, err)
		require.False(t, ok)
		require.Empty(t, rootName)
		require.Nil(t, got)
	})

	t.Run("missing nested sub agent", func(t *testing.T) {
		parent := &awaitReplyTrackingAgent{name: "parent"}
		r := &runner{
			agents: map[string]agent.Agent{"parent": parent},
		}

		got, rootName, ok, err := r.resolveAwaitUserReplyRoute(
			ctx,
			agent.AwaitUserReplyRoute{
				LookupPath: "parent/child",
			},
			ro,
		)
		require.NoError(t, err)
		require.False(t, ok)
		require.Empty(t, rootName)
		require.Nil(t, got)
	})

	t.Run("factory error", func(t *testing.T) {
		r := &runner{
			agentFactories: map[string]AgentFactory{
				"factory": func(
					context.Context,
					agent.RunOptions,
				) (agent.Agent, error) {
					return nil, errors.New("factory failed")
				},
			},
		}

		got, rootName, ok, err := r.resolveAwaitUserReplyRoute(
			ctx,
			agent.AwaitUserReplyRoute{LookupPath: "factory"},
			ro,
		)
		require.ErrorContains(t, err, "factory failed")
		require.False(t, ok)
		require.Empty(t, rootName)
		require.Nil(t, got)
	})

	t.Run("factory returned nil", func(t *testing.T) {
		r := &runner{
			agentFactories: map[string]AgentFactory{
				"factory": func(
					context.Context,
					agent.RunOptions,
				) (agent.Agent, error) {
					return nil, nil
				},
			},
		}

		got, rootName, ok, err := r.resolveAwaitUserReplyRoute(
			ctx,
			agent.AwaitUserReplyRoute{LookupPath: "factory"},
			ro,
		)
		require.ErrorContains(t, err, "returned nil")
		require.False(t, ok)
		require.Empty(t, rootName)
		require.Nil(t, got)
	})
}

func TestSplitAgentPath_TrimsEmptySegments(t *testing.T) {
	got := splitAgentPath(" / root // child / ")
	require.Equal(t, []string{"root", "child"}, got)
}
