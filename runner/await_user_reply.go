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
	"fmt"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/hook"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/privatestate"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/messageorigin"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func (r *runner) applyAwaitUserReplyRoute(
	ctx context.Context,
	key session.Key,
	sess *session.Session,
	message model.Message,
	ro agent.RunOptions,
) (agent.RunOptions, string, agent.AwaitUserReplyRoute, error) {
	if r == nil || !r.awaitUserReplyRouting {
		return ro, "", agent.AwaitUserReplyRoute{}, nil
	}
	if message.Role != model.RoleUser {
		return ro, "", agent.AwaitUserReplyRoute{}, nil
	}
	if ro.Agent != nil || ro.AgentByName != "" {
		ro, rootName, err := r.clearOverriddenAwaitUserReplyRoute(
			ctx,
			key,
			sess,
			ro,
		)
		return ro, rootName, agent.AwaitUserReplyRoute{}, err
	}

	route, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	if err != nil {
		if clearErr := r.clearAwaitUserReplyRoute(ctx, key, sess); clearErr != nil {
			return ro, "", agent.AwaitUserReplyRoute{}, fmt.Errorf(
				"runner: clear invalid await_user_reply route: %w",
				clearErr,
			)
		}
		log.Warnf("runner: ignore invalid await_user_reply route: %v", err)
		return ro, "", agent.AwaitUserReplyRoute{}, nil
	}
	if !ok {
		return ro, "", agent.AwaitUserReplyRoute{}, nil
	}
	selected, rootName, ok, err := r.resolveAwaitUserReplyRoute(
		ctx,
		route,
		ro,
	)
	if err != nil {
		return ro, "", agent.AwaitUserReplyRoute{}, err
	}
	if !ok {
		if clearErr := r.clearAwaitUserReplyRoute(ctx, key, sess); clearErr != nil {
			return ro, "", agent.AwaitUserReplyRoute{}, fmt.Errorf(
				"runner: clear stale await_user_reply route: %w",
				clearErr,
			)
		}
		log.Warnf(
			"runner: ignore stale await_user_reply route for path %q",
			route.LookupPath,
		)
		return ro, "", agent.AwaitUserReplyRoute{}, nil
	}
	if err := r.clearAwaitUserReplyRoute(ctx, key, sess); err != nil {
		return ro, "", agent.AwaitUserReplyRoute{}, fmt.Errorf(
			"runner: consume await_user_reply route: %w",
			err,
		)
	}
	ro.Agent = selected
	return ro, rootName, route, nil
}

// Only a consumed route can need recovery after an append error.
func trackReplyAppends(ctx context.Context, route agent.AwaitUserReplyRoute) context.Context {
	if route.LookupPath == "" {
		return ctx
	}
	return hook.TrackAcceptedAppends(ctx)
}

func (r *runner) handleTurnAppendError(
	ctx context.Context,
	key session.Key,
	turn *session.Session,
	inv *agent.Invocation,
	route agent.AwaitUserReplyRoute,
	appendErr error,
) error {
	if route.LookupPath == "" {
		return appendErr
	}
	if err := r.restoreAwaitUserReplyRoute(ctx, key, turn, inv, route); err != nil {
		return errors.Join(appendErr, fmt.Errorf("runner: restore await_user_reply route: %w", err))
	}
	return appendErr
}

// restoreAwaitUserReplyRoute compensates for consuming a route before the
// reply was appended. Leave any newer route visible on re-read alone.
func (r *runner) restoreAwaitUserReplyRoute(
	ctx context.Context,
	key session.Key,
	turn *session.Session,
	inv *agent.Invocation,
	route agent.AwaitUserReplyRoute,
) error {
	// A hook can fail after the backend queues an asynchronous write.
	// A fresh read need not include that event yet.
	if hook.HasAcceptedAppend(ctx, func(id string) bool {
		return messageorigin.IsCurrentTurn(inv, id)
	}) {
		return nil
	}
	// The request can be cancelled between the recovery read and write.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelledSessionPersistenceTimeout)
	defer cancel()
	// Also check the transcript for services that do not report acceptance.
	turnKey := keyFromSession(turn)
	latest, err := r.sessionService.GetSession(ctx, turnKey)
	if err != nil || latest == nil {
		return err
	}
	for _, evt := range latest.GetEvents() {
		if messageorigin.IsCurrentTurn(inv, evt.ID) {
			return nil
		}
	}
	// A member session can own the transcript, but the root owns the route.
	if turnKey != key {
		latest, err = r.sessionService.GetSession(ctx, key, session.WithEventNum(1))
		if err != nil || latest == nil {
			return err
		}
	}
	if _, pending, err := agent.PendingAwaitUserReplyRoute(latest); err != nil || pending {
		return err
	}
	state, err := route.State()
	if err != nil {
		return err
	}
	if writer := privatestate.ConditionalWriterFor(r.sessionService); writer != nil {
		return writer.UpdateSessionStateIfEmpty(ctx, key, state)
	}
	// The base session service only supports a best-effort read then write.
	return r.sessionService.UpdateSessionState(ctx, key, state)
}

func (r *runner) clearOverriddenAwaitUserReplyRoute(
	ctx context.Context,
	key session.Key,
	sess *session.Session,
	ro agent.RunOptions,
) (agent.RunOptions, string, error) {
	_, ok, err := agent.PendingAwaitUserReplyRoute(sess)
	if err != nil {
		if clearErr := r.clearAwaitUserReplyRoute(ctx, key, sess); clearErr != nil {
			return ro, "", fmt.Errorf(
				"runner: clear invalid await_user_reply route: %w",
				clearErr,
			)
		}
		log.Warnf("runner: ignore invalid await_user_reply route: %v", err)
		return ro, "", nil
	}
	if !ok {
		return ro, "", nil
	}
	if err := r.clearAwaitUserReplyRoute(ctx, key, sess); err != nil {
		return ro, "", fmt.Errorf(
			"runner: clear overridden await_user_reply route: %w",
			err,
		)
	}
	return ro, "", nil
}

func (r *runner) clearAwaitUserReplyRoute(
	ctx context.Context,
	key session.Key,
	sess *session.Session,
) error {
	if r == nil || r.sessionService == nil {
		return nil
	}
	state := agent.ClearAwaitUserReplyRouteState()
	if err := r.sessionService.UpdateSessionState(ctx, key, state); err != nil {
		return err
	}
	if sess == nil {
		return nil
	}
	for stateKey := range state {
		sess.SetState(stateKey, nil)
	}
	return nil
}
