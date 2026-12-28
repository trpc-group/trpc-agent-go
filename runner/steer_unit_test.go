//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestSteerDeduperAndFallbackUnitEdgeCases(t *testing.T) {
	require.Nil(t, cloneEventPreservingID(nil))

	// Nil / empty deduper guards.
	var nilDeduper *eventPersistenceDeduper
	rec, owner, snap, err := nilDeduper.claimPlugin(context.Background(), "e1")
	require.Nil(t, rec)
	require.True(t, owner)
	require.Nil(t, snap)
	require.NoError(t, err)
	nilDeduper.finishPlugin("e1", nil, nil, nil)
	nilDeduper.releasePluginSnapshot("e1")
	require.False(t, nilDeduper.isPersisted("e1"))
	settled, already, termErr := nilDeduper.settledStatus("e1")
	require.False(t, settled)
	require.False(t, already)
	require.NoError(t, termErr)
	nilDeduper.finishTerminal("e1", nil, nil)

	// claimPlugin with nil ctx, released unsettled snapshot, released settled snapshot,
	// canceled waiter, and finishTerminal with nil error default.
	var d eventPersistenceDeduper
	r1, o1, _, e1 := d.claimPlugin(context.TODO(), "ev-rel")
	require.True(t, o1)
	require.NoError(t, e1)
	ev := event.NewResponseEvent("inv", "a", &model.Response{
		Choices: []model.Choice{{Message: model.NewAssistantMessage("ok")}},
	})
	ev.ID = "ev-rel"
	ev.ParentMetadata = &event.ParentInvocationMetadata{TriggerName: "p"}
	d.finishPlugin("ev-rel", r1, ev, nil)
	// Calling finishPlugin twice is a no-op.
	d.finishPlugin("ev-rel", r1, ev, errors.New("ignored"))
	d.releasePluginSnapshot("ev-rel")
	_, o2, _, e2 := d.claimPlugin(context.Background(), "ev-rel")
	require.False(t, o2)
	require.ErrorContains(t, e2, "snapshot already released")

	// Mark settled terminal with nil error -> default message, then claimPlugin returns errPluginPersistenceSettled.
	pRec, proceed, _, sErr := d.startStatus(context.Background(), "ev-rel")
	require.True(t, proceed)
	require.NoError(t, sErr)
	d.finishTerminal("ev-rel", pRec, nil)
	settled, already, termErr = d.settledStatus("ev-rel")
	require.True(t, settled)
	require.False(t, already)
	require.ErrorContains(t, termErr, "without retryable proof")
	_, o3, _, e3 := d.claimPlugin(context.Background(), "ev-rel")
	require.False(t, o3)
	require.ErrorIs(t, e3, errPluginPersistenceSettled)

	// Waiter canceled while plugin is in-flight.
	rWait, oWait, _, _ := d.claimPlugin(context.Background(), "ev-wait")
	require.True(t, oWait)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, oCancel, _, eCancel := d.claimPlugin(canceledCtx, "ev-wait")
	require.False(t, oCancel)
	require.ErrorIs(t, eCancel, context.Canceled)
	d.finishPlugin("ev-wait", rWait, nil, errors.New("done"))

	// persistActiveFallbackEvent nil / already persisted / settled terminal / errPluginPersistenceSettled.
	svc := inmemory.NewSessionService()
	defer svc.Close()
	r := NewRunner("app-u", llmagent.New("a"), WithSessionService(svc)).(*runner)
	defer r.Close()
	sess, err := svc.CreateSession(context.Background(), session.Key{AppName: "app-u", UserID: "u", SessionID: "s"}, nil)
	require.NoError(t, err)
	inv := agent.NewInvocation(agent.WithInvocationID("inv-u"))

	require.NoError(t, r.persistActiveFallbackEvent(context.Background(), inv, sess, nil, &d))
	evTerm := event.New("inv-u", "a")
	evTerm.ID = "ev-rel"
	require.ErrorContains(t, r.persistActiveFallbackEvent(context.Background(), inv, sess, evTerm, &d), "without retryable proof")

	// Already persisted path.
	pRec2, proceed2, _, _ := d.startStatus(context.Background(), "ev-done")
	require.True(t, proceed2)
	d.finish("ev-done", pRec2, true)
	require.True(t, d.isPersisted("ev-done"))
	evDone := event.New("inv-u", "a")
	evDone.ID = "ev-done"
	require.NoError(t, r.persistActiveFallbackEvent(context.Background(), inv, sess, evDone, &d))

	// applyEventPluginsStrict nil/passthrough/error/panic.
	out, err := r.applyEventPluginsStrict(context.Background(), inv, nil)
	require.Nil(t, out)
	require.NoError(t, err)
	for _, mode := range []string{"nil-return", "err", "panic"} {
		pm, pmErr := plugin.NewManager(&steerValidationEventPlugin{
			name: "p-" + mode,
			fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				switch mode {
				case "err":
					return nil, errors.New("strict-err")
				case "panic":
					panic("strict-panic")
				default:
					return nil, nil
				}
			},
		})
		require.NoError(t, pmErr)
		pInv := agent.NewInvocation(agent.WithInvocationPlugins(pm))
		e := event.New("inv-p", "a")
		got, gErr := r.applyEventPluginsStrict(context.Background(), pInv, e)
		switch mode {
		case "nil-return":
			require.NoError(t, gErr)
			require.Same(t, e, got)
		case "err":
			require.Nil(t, got)
			require.ErrorContains(t, gErr, "strict-err")
		case "panic":
			require.Nil(t, got)
			require.ErrorContains(t, gErr, "event plugin panicked")
		}
	}

	// recordSteerPluginRejection & isPureRunContextError edge cases.
	recordSteerPluginRejection(context.Background(), nil, nil, nil)
	require.False(t, isPureRunContextError(nil, context.Canceled))
	require.False(t, isPureRunContextError(context.Canceled, nil))
	require.True(t, isPureRunContextError(errors.Join(nil, context.Canceled), context.Canceled))
	require.False(t, isPureRunContextError(errors.Join(nil, nil), context.Canceled))
	require.True(t, isPureRunContextError(fmt.Errorf("w: %w", context.DeadlineExceeded), context.DeadlineExceeded))

	// applyPluginsForLoopEvent !owner branches.
	var d2 eventPersistenceDeduper
	recFail, _, _, _ := d2.claimPlugin(context.Background(), "ev-pf")
	d2.finishPlugin("ev-pf", recFail, nil, errors.New("cached plugin fail"))
	invLoop := agent.NewInvocation(agent.WithInvocationID("inv-loop"))
	steer.Attach(invLoop, steer.NewQueue())
	steer.EnableInterrupt(invLoop)
	loop := &eventLoopContext{invocation: invLoop, sharedPersistedEvents: &d2}
	sr := &steerEventReceipt{invocation: invLoop, id: "ev-pf", needsPersistence: true, required: true}
	gotEvt, ok := r.applyPluginsForLoopEvent(context.Background(), loop, event.New("inv-loop", "a"), sr, false, false, false)
	require.False(t, ok)
	require.Nil(t, gotEvt)
	require.True(t, loop.steerPluginRejected)

	// Wrapper InterruptOnUserMessageEnabled methods.
	var nilSel *candidateSelectorAgent
	require.False(t, nilSel.InterruptOnUserMessageEnabled())
	sel := &candidateSelectorAgent{inner: llmagent.New("a", llmagent.WithInterruptOnUserMessage(true))}
	require.True(t, sel.InterruptOnUserMessageEnabled())
	var nilRalph *ralphLoopAgent
	require.False(t, nilRalph.InterruptOnUserMessageEnabled())
	rl := &ralphLoopAgent{inner: llmagent.New("a", llmagent.WithInterruptOnUserMessage(true))}
	require.True(t, rl.InterruptOnUserMessageEnabled())

	// appender.WithActiveFallback check with runner fallback.
	_ = appender.WithActiveFallback(context.Background(), invLoop)
}

func TestSteerValidationHelpersUnitEdgeCases(t *testing.T) {
	// Nil invocation / session helpers.
	recordRequiredInitialEvent(nil, requiredInitialEvent{})
	clearRequiredInitialEvents(nil)
	require.False(t, sessionHasEventID(nil, "id"))
	require.False(t, sessionHasEventID(session.NewSession("a", "u", "s"), ""))
	require.ErrorContains(t, validatePublicEventIDBeforeAppend(nil, "", "kind"), "missing public event ID")

	sess := session.NewSession("app", "user", "s1")
	existing := event.NewResponseEvent("inv", authorUser, &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("Q1")}},
	})
	existing.ID = "dup-id"
	existing.RequestID = "req-1"
	sess.Events = append(sess.Events, *existing)
	require.ErrorContains(t, validatePublicEventIDBeforeAppend(sess, "dup-id", "kind"), "collides")

	// validateInitialTurnEventAfterPlugins nil/empty ID & collision.
	require.ErrorContains(t, validateInitialTurnEventAfterPlugins(sess, nil, eventHistoryExpectation{}), "missing event ID")
	require.ErrorContains(t, validateInitialTurnEventAfterPlugins(sess, existing, eventHistoryExpectation{needsHistory: true}), "collides")

	// newInitialEventPreFinalValidator error branches.
	validator := newInitialEventPreFinalValidator(sess, "id-1", "req-1", "inv-1", eventHistoryExpectation{needsHistory: true})
	require.ErrorContains(t, validator(nil), "altered initial event target")
	require.ErrorContains(t, validator(&session.AppendEventContext{Session: sess, Event: &event.Event{ID: "wrong"}}), "altered initial event ID")
	require.ErrorContains(t, validator(&session.AppendEventContext{Session: sess, Event: &event.Event{ID: "id-1", RequestID: "wrong"}}), "request ID")
	require.ErrorContains(t, validator(&session.AppendEventContext{Session: sess, Event: &event.Event{ID: "id-1", RequestID: "req-1", InvocationID: "wrong"}}), "invocation ID")

	// verifySessionInitialEventsBatch: nil session, missing, out-of-order.
	req1 := requiredInitialEvent{sess: sess, eventID: "dup-id", requestID: "req-1", invocationID: "inv"}
	require.ErrorContains(t, verifySessionInitialEventsBatch(nil, []requiredInitialEvent{req1}), "missing from session")
	require.ErrorContains(t, verifySessionInitialEventsBatch(sess, []requiredInitialEvent{{sess: sess, eventID: "absent"}}), "missing from session")
	require.ErrorContains(t, verifySessionInitialEventsBatch(sess, []requiredInitialEvent{req1, req1}), "out of order")

	// findIndexedSessionEvent & findVerifiedSessionEventIndex mismatch paths.
	_, ok := findVerifiedSessionEventIndex(requiredInitialEvent{})
	require.False(t, ok)
	_, ok = findVerifiedSessionEventIndex(requiredInitialEvent{sess: sess, eventID: "dup-id", requestID: "other"})
	require.False(t, ok)
	_, ok = findVerifiedSessionEventIndex(requiredInitialEvent{sess: sess, eventID: "dup-id", requestID: "req-1", invocationID: "other"})
	require.False(t, ok)
	_, ok = findVerifiedSessionEventIndex(requiredInitialEvent{sess: sess, eventID: "dup-id", requestID: "req-1", invocationID: "inv"})
	require.True(t, ok)

	// validateQueuedUserMessageEvent & hasConsumedQueuedUserStatus.
	require.False(t, hasConsumedQueuedUserStatus(nil))
	require.False(t, hasConsumedQueuedUserStatus(&event.Event{Extensions: map[string]json.RawMessage{
		steer.ExtensionKeyQueuedUserMessage: json.RawMessage(`{invalid`),
	}}))
	require.ErrorContains(t, validateQueuedUserMessageEvent(nil, "e1", "stage"), "structure")

	// validateEventHistoryShape: nil, choice count mismatch, user role mismatch, provider identity, tool mismatches.
	exp := eventHistoryExpectation{
		needsHistory:                 true,
		expectedChoiceRoles:          []model.Role{""},
		expectedProviderActionSource: "src-1",
	}
	require.ErrorContains(t, exp.validate(nil, "e1", "stage"), "nil event")
	userAsst := event.NewResponseEvent("inv", authorUser, &model.Response{
		Choices: []model.Choice{{Message: model.NewAssistantMessage("hijacked")}},
	})
	require.ErrorContains(t, exp.validateChoiceRoles(userAsst, "e1", "stage"), "changed user event")
	twoChoices := event.NewResponseEvent("inv", authorUser, &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("a")}, {Message: model.NewUserMessage("b")}},
	})
	require.ErrorContains(t, exp.validateChoiceRoles(twoChoices, "e1", "stage"), "changed choice count")

	// providerPayloadEquivalent & validateProviderIdentity
	require.False(t, providerPayloadEquivalent([]byte(`{"a":1}`), nil))
	require.False(t, providerPayloadEquivalent([]byte(`{invalid`), []byte(`{"a":1}`)))
	require.True(t, providerPayloadEquivalent([]byte(`{"a": 1}`), []byte(`{"a":1}`)))
	expNoSrc := eventHistoryExpectation{}
	injectedEvt := event.NewResponseEvent("inv", "a", &model.Response{})
	require.NoError(t, event.SetExtension(injectedEvt, providerActionSourceExtKey, "bad"))
	require.ErrorContains(t, expNoSrc.validateProviderIdentity(injectedEvt, "e1", "stage"), "injected provider action source")
	require.ErrorContains(t, exp.validateProviderIdentity(event.NewResponseEvent("inv", "a", &model.Response{}), "e1", "stage"), "corrupted provider action source")

	// validateStateKeysAfterPlugins & verifyStoredState & verifyStoredHistory & validateOutgoingEvent.
	inv := agent.NewInvocation(agent.WithInvocationID("inv-s"))
	steer.Attach(inv, steer.NewQueue())
	steer.EnableInterrupt(inv)
	sr := &steerEventReceipt{
		invocation:          inv,
		id:                  "sr-1",
		needsPersistence:    true,
		needsHistory:        true,
		isQueuedUserMessage: true,
		expectedStateKeys:   []string{"k1"},
	}
	require.ErrorContains(t, sr.validateStateKeysAfterPlugins(&event.Event{}), "removed required state key")
	require.NoError(t, sr.validateStateKeysAfterPlugins(&event.Event{StateDelta: map[string][]byte{"k1": nil}}))
	require.ErrorContains(t, sr.verifyStoredState(nil), "target session unavailable")
	require.ErrorContains(t, sr.verifyStoredState(sess), "missing from session")
	sess.SetState("k1", []byte("non-nil"))
	require.ErrorContains(t, sr.verifyStoredState(sess), "value mismatch")

	_, err := sr.verifyStoredHistory(nil, "id", "", "")
	require.ErrorContains(t, err, "unavailable")
	_, err = sr.verifyStoredHistory(sess, "missing-id", "", "")
	require.ErrorContains(t, err, "missing from session")
	_, err = sr.verifyStoredHistory(sess, "dup-id", "req-1", "inv")
	require.ErrorContains(t, err, "invalid status")

	require.ErrorContains(t, sr.validateOutgoingEvent(nil, "p1"), "outgoing event ID changed")
	require.ErrorContains(t, sr.validateOutgoingEvent(&event.Event{ID: "p1"}, "p1"), "status corrupted")

	// persisted nil receipt & not persisted error.
	var nilSR *steerEventReceipt
	require.True(t, nilSR.persisted(false, nil))
	require.False(t, sr.persisted(false, nil))
	require.ErrorContains(t, steer.Err(inv), "was not persisted")

	// applySteerPluginFailureOutcome nil guard.
	r := &runner{}
	r.applySteerPluginFailureOutcome(nil, nil)

	// newSteerEventPreFinalValidator error branches.
	pfv := newSteerEventPreFinalValidator(sess, "pub-1", "req-1", "inv-1", sr, "kind")
	require.ErrorContains(t, pfv(nil), "altered kind target")
	require.ErrorContains(t, pfv(&session.AppendEventContext{Session: sess, Event: &event.Event{ID: "bad"}}), "altered kind ID")
	require.ErrorContains(t, pfv(&session.AppendEventContext{Session: sess, Event: &event.Event{ID: "pub-1", RequestID: "bad"}}), "request ID")
	require.ErrorContains(t, pfv(&session.AppendEventContext{Session: sess, Event: &event.Event{ID: "pub-1", RequestID: "req-1", InvocationID: "bad"}}), "invocation ID")
	badQueued := event.NewResponseEvent("inv-1", authorUser, &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("hi")}},
	})
	badQueued.ID = "pub-1"
	badQueued.RequestID = "req-1"
	require.ErrorContains(t, pfv(&session.AppendEventContext{Session: sess, Event: badQueued}), "queued user message status")

	// steerEventReceipt.accept nil / required / validation failure.
	require.True(t, nilSR.accept(badQueued))
	require.False(t, nilSR.accept(nil))
	invAcc := agent.NewInvocation(agent.WithInvocationID("inv-acc"))
	steer.Attach(invAcc, steer.NewQueue())
	steer.EnableInterrupt(invAcc)
	srAcc := &steerEventReceipt{invocation: invAcc, id: "e-acc", required: true, isModelInterrupted: true}
	require.False(t, srAcc.accept(nil))
	require.ErrorContains(t, steer.Err(invAcc), "filtered by plugin")

	// recordSteeredInterruptedAssistantDelta response ID restoration & resetSteeredAccumulator.
	invDraft := agent.NewInvocation(agent.WithInvocationID("inv-draft"))
	enablePersist := true
	invDraft.RunOptions.PersistInterruptedAssistant = &enablePersist
	steer.Attach(invDraft, steer.NewQueue())
	steer.EnableInterrupt(invDraft)
	draftLoop := &eventLoopContext{
		invocation:            invDraft,
		sess:                  sess,
		interruptedAssistants: map[string]*interruptedAssistantAccumulator{},
	}
	draftRunner := &runner{}
	deltaEvt := event.NewResponseEvent("inv-draft", "a", &model.Response{
		ID:        "renamed-resp",
		IsPartial: true,
		Choices:   []model.Choice{{Delta: model.NewAssistantMessage("part")}},
	})
	draftRunner.recordSteeredInterruptedAssistantDelta(draftLoop, deltaEvt, sess, &steerEventReceipt{
		invocation:         invDraft,
		originalResponseID: "orig-resp",
	})
	acc := &interruptedAssistantAccumulator{responseID: "old-id", choiceContent: map[int]*strings.Builder{}}
	resetSteeredAccumulator(draftLoop, acc, "new-id")
	require.Nil(t, acc.choiceContent)

	// restoreFallbackEventMetadata nil guard.
	restoreFallbackEventMetadata(nil, nil, nil, false, false)

	// applyPluginsForLoopEvent !owner with cachedSnap rejected by accept.
	var d3 eventPersistenceDeduper
	r3, _, _, _ := d3.claimPlugin(context.Background(), "ev-cached")
	cachedEvt := event.NewResponseEvent("inv-c", "a", &model.Response{
		Choices: []model.Choice{{Message: model.NewAssistantMessage("cached")}},
	})
	cachedEvt.ID = "ev-cached"
	d3.finishPlugin("ev-cached", r3, cachedEvt, nil)
	invC := agent.NewInvocation(agent.WithInvocationID("inv-c"))
	steer.Attach(invC, steer.NewQueue())
	steer.EnableInterrupt(invC)
	steer.Fail(invC, errors.New("already failed"))
	loopC := &eventLoopContext{invocation: invC, sharedPersistedEvents: &d3}
	srC := &steerEventReceipt{invocation: invC, id: "ev-cached", needsPersistence: true}
	gotC, okC := draftRunner.applyPluginsForLoopEvent(context.Background(), loopC, cachedEvt, srC, false, false, false)
	require.False(t, okC)
	require.Nil(t, gotC)

	// Avoid unused time import if needed.
	_ = time.Second
}
