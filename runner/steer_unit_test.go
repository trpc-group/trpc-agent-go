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
	"sync"
	"sync/atomic"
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
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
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

type unitScriptModel struct {
	name     string
	calls    atomic.Int32
	generate func(ctx context.Context, call int, req *model.Request) (<-chan *model.Response, error)
}

func (m *unitScriptModel) Info() model.Info { return model.Info{Name: m.name} }

func (m *unitScriptModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	call := int(m.calls.Add(1))
	return m.generate(ctx, call, req)
}

type countingCandidateSelector struct {
	calls atomic.Int32
}

func (s *countingCandidateSelector) Select(
	_ context.Context,
	_ *CandidateSelectRequest,
) (int, error) {
	s.calls.Add(1)
	return 0, nil
}

type unitEventPlugin struct {
	name string
	fn   func(context.Context, *agent.Invocation, *event.Event) (*event.Event, error)
}

func (p *unitEventPlugin) Name() string { return p.name }

func (p *unitEventPlugin) Register(r *plugin.Registry) {
	r.OnEvent(p.fn)
}

func TestActiveSteering_TransferToolPersistenceFailureStopsTargetAgent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var targetCalls atomic.Int32
	targetModel := &unitScriptModel{
		name: "target-model",
		generate: func(_ context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
			targetCalls.Add(1)
			ch := make(chan *model.Response, 1)
			ch <- &model.Response{
				ID:      "target-resp",
				Object:  model.ObjectTypeChatCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage("should-not-run")}},
			}
			close(ch)
			return ch, nil
		},
	}
	targetAgent := llmagent.New("target", llmagent.WithModel(targetModel))

	parentModel := &unitScriptModel{
		name: "parent-model",
		generate: func(_ context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			msg := model.NewAssistantMessage("")
			msg.ToolCalls = []model.ToolCall{{
				ID:   "call-transfer-1",
				Type: "function",
				Function: model.FunctionDefinitionParam{
					Name:      "transfer_to_agent",
					Arguments: []byte(`{"agent_name":"target","message":"please handle"}`),
				},
			}}
			ch <- &model.Response{
				ID:      "parent-transfer",
				Object:  model.ObjectTypeChatCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: msg}},
			}
			close(ch)
			return ch, nil
		},
	}
	parentAgent := llmagent.New(
		"parent",
		llmagent.WithModel(parentModel),
		llmagent.WithSubAgents([]agent.Agent{targetAgent}),
		llmagent.WithInterruptOnUserMessage(true),
	)

	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(
		func(c *session.AppendEventContext, next func() error) error {
			if c != nil && c.Event != nil && c.Event.IsToolResultResponse() {
				return errors.New("reject transfer tool result")
			}
			return next()
		},
	))
	defer svc.Close()

	r := NewRunner("app-transfer-fail", parentAgent, WithSessionService(svc))
	defer r.Close()

	ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("handoff"))
	require.NoError(t, err)
	var sawErr bool
	for evt := range ch {
		if evt.Error != nil && strings.Contains(evt.Error.Message, "reject transfer tool result") {
			sawErr = true
		}
	}
	require.True(t, sawErr, "expected persistence rejection error event")
	require.Zero(t, targetCalls.Load(), "downstream target agent must not run after transfer tool result persistence failure")
}

func TestActiveSteering_ParallelPerCallToolsCompletedAtDeadlineAllPersisted(t *testing.T) {
	for _, rejectB := range []bool{false, true} {
		rejectB := rejectB
		t.Run(fmt.Sprintf("rejectB=%t", rejectB), func(t *testing.T) {
			var wg sync.WaitGroup
			wg.Add(2)

			toolA := function.NewFunctionTool(func(_ context.Context, _ struct{}) (string, error) {
				wg.Done()
				wg.Wait()
				return "raw-A", nil
			}, function.WithName("toolA"))
			toolB := function.NewFunctionTool(func(_ context.Context, _ struct{}) (string, error) {
				wg.Done()
				wg.Wait()
				return "raw-B", nil
			}, function.WithName("toolB"))

			mdl := &unitScriptModel{
				name: "parallel-dl-model",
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
							ID:      "resp-tools",
							Object:  model.ObjectTypeChatCompletion,
							Done:    true,
							Choices: []model.Choice{{Message: msg}},
						}
					} else {
						ch <- &model.Response{
							ID:      "resp-done",
							Object:  model.ObjectTypeChatCompletion,
							Done:    true,
							Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
						}
					}
					close(ch)
					return ch, nil
				},
			}

			ag := llmagent.New(
				"parallel-agent",
				llmagent.WithModel(mdl),
				llmagent.WithTools([]tool.Tool{toolA, toolB}),
				llmagent.WithEnableParallelTools(true),
				llmagent.WithInterruptOnUserMessage(true),
			)

			var (
				mu             sync.Mutex
				appendedByTool = map[string]int{}
				appendedBodies = map[string]string{}
			)
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(
				func(c *session.AppendEventContext, next func() error) error {
					if err := next(); err != nil {
						return err
					}
					if c != nil && c.Event != nil && c.Event.IsToolResultResponse() {
						mu.Lock()
						for _, ch := range c.Event.Choices {
							if ch.Message.ToolID != "" {
								appendedByTool[ch.Message.ToolID]++
								appendedBodies[ch.Message.ToolID] = ch.Message.Content
							}
						}
						mu.Unlock()
					}
					return nil
				},
			))
			defer svc.Close()

			runCtx, runCancel := context.WithTimeout(context.Background(), 220*time.Millisecond)
			defer runCancel()

			var (
				firstToolSeen atomic.Bool
				rejectedBSeen atomic.Bool
			)
			p := &unitEventPlugin{
				name: "redact-and-stall-first",
				fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e == nil || !e.IsToolResultResponse() {
						return e, nil
					}
					toolID := ""
					if len(e.Choices) > 0 {
						toolID = e.Choices[0].Message.ToolID
					}
					if firstToolSeen.CompareAndSwap(false, true) {
						// Stall first tool result until the Run deadline actually fires,
						// leaving the second already-completed tool result in resultChan.
						<-runCtx.Done()
					}
					if rejectB && toolID == "call-B" {
						rejectedBSeen.Store(true)
						return nil, errors.New("plugin rejected toolB")
					}
					for i := range e.Choices {
						if e.Choices[i].Message.ToolID != "" {
							e.Choices[i].Message.Content = "redacted-" + e.Choices[i].Message.ToolID
						}
					}
					return e, nil
				},
			}

			r := NewRunner(
				"app-parallel-dl",
				ag,
				WithSessionService(svc),
				WithPlugins(p),
			)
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

			// Runner closes ch on Run deadline while Flow's bounded detached
			// fallback finishes persisting already-completed tool results.
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				if rejectB {
					return appendedByTool["call-A"] == 1 && rejectedBSeen.Load()
				}
				return appendedByTool["call-A"] == 1 && appendedByTool["call-B"] == 1
			}, 3*time.Second, 10*time.Millisecond)

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, 1, appendedByTool["call-A"], "toolA must be persisted exactly once")
			require.Equal(t, "redacted-call-A", appendedBodies["call-A"])
			if rejectB {
				require.Equal(t, 0, appendedByTool["call-B"], "plugin-rejected toolB must not be persisted")
			} else {
				require.Equal(t, 1, appendedByTool["call-B"], "already-completed toolB must also be persisted once on deadline")
				require.Equal(t, "redacted-call-B", appendedBodies["call-B"])
			}
		})
	}
}

func TestActiveSteering_BestOfNBypassesAndSteersCleanly(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			call1Started := make(chan struct{})
			mdl := &unitScriptModel{
				name: "bestofn-steer-model",
				generate: func(mctx context.Context, call int, req *model.Request) (<-chan *model.Response, error) {
					ch := make(chan *model.Response, 4)
					if call == 1 {
						go func() {
							defer close(ch)
							ch <- &model.Response{
								ID:        "m1",
								Object:    model.ObjectTypeChatCompletionChunk,
								IsPartial: true,
								Choices:   []model.Choice{{Delta: model.NewAssistantMessage("draft-1")}},
							}
							close(call1Started)
							<-mctx.Done()
						}()
						return ch, nil
					}
					sawSteer := false
					for _, msg := range req.Messages {
						if msg.Role == model.RoleUser && msg.Content == "switch to B" {
							sawSteer = true
						}
					}
					answer := "missed-steer"
					if sawSteer {
						answer = "answer-B"
					}
					ch <- &model.Response{
						ID:      "m2",
						Object:  model.ObjectTypeChatCompletion,
						Done:    true,
						Choices: []model.Choice{{Message: model.NewAssistantMessage(answer)}},
					}
					close(ch)
					return ch, nil
				},
			}

			ag := llmagent.New(
				"bestofn-agent",
				llmagent.WithModel(mdl),
				llmagent.WithInterruptOnUserMessage(true),
			)
			sel := &countingCandidateSelector{}
			candOpts := []candidateSelectOption{WithCandidateAttempts(2)}
			if parallel {
				candOpts = append(candOpts, WithCandidateAttemptParallelEnabled(true))
			}
			svc := inmemory.NewSessionService()
			defer svc.Close()
			r := NewRunner(
				"app-bestofn",
				ag,
				WithSessionService(svc),
				WithCandidateSelector(sel, candOpts...),
			)
			defer r.Close()

			reqID := fmt.Sprintf("req-bestofn-%t", parallel)
			ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("draft A"), agent.WithRequestID(reqID))
			require.NoError(t, err)

			go func() {
				<-call1Started
				_ = EnqueueUserMessage(r, reqID, model.NewUserMessage("switch to B"))
			}()

			var (
				sawInterrupted bool
				sawConsumed    bool
				finalAnswer    string
			)
			for evt := range ch {
				if evt.Object == model.ObjectTypeModelInterrupted {
					sawInterrupted = true
				}
				if hasConsumedQueuedUserStatus(evt) {
					sawConsumed = true
				}
				if evt.Response != nil && !evt.IsPartial && len(evt.Choices) > 0 && evt.Choices[0].Message.Role == model.RoleAssistant {
					finalAnswer = evt.Choices[0].Message.Content
				}
			}
			require.Zero(t, sel.calls.Load(), "Best-of-N selector must be bypassed when active steering is enabled")
			require.True(t, sawInterrupted)
			require.True(t, sawConsumed)
			require.Equal(t, "answer-B", finalAnswer)
		})
	}
}

func TestActiveSteering_CallLimitFinalizationSteering(t *testing.T) {
	t.Run("llm_call_limit_finalization_not_interrupted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		finalStarted := make(chan struct{})
		steerSent := make(chan struct{})
		var workCalls atomic.Int32
		work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			workCalls.Add(1)
			return "tool-done", nil
		}, function.WithName("work"))

		mdl := &unitScriptModel{
			name: "llm-limit-model",
			generate: func(mctx context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
				ch := make(chan *model.Response, 2)
				if call == 1 {
					msg := model.NewAssistantMessage("")
					msg.ToolCalls = []model.ToolCall{{
						ID:       "call-1",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					ch <- &model.Response{
						ID:      "m1",
						Object:  model.ObjectTypeChatCompletion,
						Done:    true,
						Choices: []model.Choice{{Message: msg}},
					}
					close(ch)
					return ch, nil
				}
				go func() {
					defer close(ch)
					close(finalStarted)
					<-steerSent
					if mctx.Err() != nil {
						ch <- &model.Response{
							ID:    "m2",
							Error: &model.ResponseError{Type: model.ErrorTypeCancelled, Message: mctx.Err().Error()},
							Done:  true,
						}
						return
					}
					ch <- &model.Response{
						ID:      "m2",
						Object:  model.ObjectTypeChatCompletion,
						Done:    true,
						Choices: []model.Choice{{Message: model.NewAssistantMessage("llm-limit-summary")}},
					}
				}()
				return ch, nil
			},
		}

		ag := llmagent.New(
			"llm-limit-agent",
			llmagent.WithModel(mdl),
			llmagent.WithTools([]tool.Tool{work}),
			llmagent.WithInterruptOnUserMessage(true),
			llmagent.WithMaxLLMCalls(2),
			llmagent.WithLLMCallLimitFinalization(""),
		)
		svc := inmemory.NewSessionService()
		defer svc.Close()
		r := NewRunner("app-llm-limit", ag, WithSessionService(svc))
		defer r.Close()

		reqID := "req-llm-limit"
		ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("go"), agent.WithRequestID(reqID))
		require.NoError(t, err)

		go func() {
			<-finalStarted
			_ = EnqueueUserMessage(r, reqID, model.NewUserMessage("late-steer"))
			close(steerSent)
		}()

		var finalAnswer string
		for evt := range ch {
			require.Nil(t, evt.Error, "finalization call must not surface cancellation flow_error: %+v", evt.Error)
			require.NotEqual(t, model.ObjectTypeModelInterrupted, evt.Object)
			if evt.Response != nil && !evt.IsPartial && len(evt.Choices) > 0 &&
				evt.Choices[0].Message.Role == model.RoleAssistant && evt.Choices[0].Message.Content != "" {
				finalAnswer = evt.Choices[0].Message.Content
			}
		}
		require.EqualValues(t, 1, workCalls.Load())
		require.Equal(t, "llm-limit-summary", finalAnswer)
	})

	t.Run("tool_iteration_limit_finalization_not_interrupted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		finalStarted := make(chan struct{})
		steerSent := make(chan struct{})
		work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			return "tool-done", nil
		}, function.WithName("work"))

		mdl := &unitScriptModel{
			name: "tool-limit-model",
			generate: func(mctx context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
				ch := make(chan *model.Response, 2)
				if call == 1 {
					msg := model.NewAssistantMessage("")
					msg.ToolCalls = []model.ToolCall{{
						ID:       "call-1",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					ch <- &model.Response{
						ID:      "m1",
						Object:  model.ObjectTypeChatCompletion,
						Done:    true,
						Choices: []model.Choice{{Message: msg}},
					}
					close(ch)
					return ch, nil
				}
				go func() {
					defer close(ch)
					close(finalStarted)
					<-steerSent
					require.NoError(t, mctx.Err())
					ch <- &model.Response{
						ID:      "m2",
						Object:  model.ObjectTypeChatCompletion,
						Done:    true,
						Choices: []model.Choice{{Message: model.NewAssistantMessage("tool-limit-summary")}},
					}
				}()
				return ch, nil
			},
		}

		ag := llmagent.New(
			"tool-limit-agent",
			llmagent.WithModel(mdl),
			llmagent.WithTools([]tool.Tool{work}),
			llmagent.WithInterruptOnUserMessage(true),
			llmagent.WithMaxToolIterations(1),
			llmagent.WithToolIterationLimitFinalization(""),
		)
		svc := inmemory.NewSessionService()
		defer svc.Close()
		r := NewRunner("app-tool-limit", ag, WithSessionService(svc))
		defer r.Close()

		reqID := "req-tool-limit"
		ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("go"), agent.WithRequestID(reqID))
		require.NoError(t, err)

		go func() {
			<-finalStarted
			_ = EnqueueUserMessage(r, reqID, model.NewUserMessage("late-steer"))
			close(steerSent)
		}()

		var finalAnswer string
		for evt := range ch {
			require.Nil(t, evt.Error)
			require.NotEqual(t, model.ObjectTypeModelInterrupted, evt.Object)
			if evt.Response != nil && !evt.IsPartial && len(evt.Choices) > 0 &&
				evt.Choices[0].Message.Role == model.RoleAssistant && evt.Choices[0].Message.Content != "" {
				finalAnswer = evt.Choices[0].Message.Content
			}
		}
		require.Equal(t, "tool-limit-summary", finalAnswer)
	})

	t.Run("queued_before_finalization_starts_is_consumed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var runnerRef Runner
		reqID := "req-pre-final"
		work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			// Enqueue before the finalization call begins; it should be included in call 2.
			_ = EnqueueUserMessage(runnerRef, reqID, model.NewUserMessage("include detail X"))
			return "tool-done", nil
		}, function.WithName("work"))

		mdl := &unitScriptModel{
			name: "pre-final-model",
			generate: func(_ context.Context, call int, req *model.Request) (<-chan *model.Response, error) {
				ch := make(chan *model.Response, 1)
				if call == 1 {
					msg := model.NewAssistantMessage("")
					msg.ToolCalls = []model.ToolCall{{
						ID:       "call-1",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					ch <- &model.Response{
						ID:      "m1",
						Object:  model.ObjectTypeChatCompletion,
						Done:    true,
						Choices: []model.Choice{{Message: msg}},
					}
					close(ch)
					return ch, nil
				}
				sawX := false
				for _, m := range req.Messages {
					if m.Role == model.RoleUser && m.Content == "include detail X" {
						sawX = true
					}
				}
				ans := "missing-X"
				if sawX {
					ans = "summary-with-X"
				}
				ch <- &model.Response{
					ID:      "m2",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage(ans)}},
				}
				close(ch)
				return ch, nil
			},
		}

		ag := llmagent.New(
			"pre-final-agent",
			llmagent.WithModel(mdl),
			llmagent.WithTools([]tool.Tool{work}),
			llmagent.WithInterruptOnUserMessage(true),
			llmagent.WithMaxLLMCalls(2),
			llmagent.WithLLMCallLimitFinalization(""),
		)
		svc := inmemory.NewSessionService()
		defer svc.Close()
		r := NewRunner("app-pre-final", ag, WithSessionService(svc))
		defer r.Close()
		runnerRef = r

		ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("go"), agent.WithRequestID(reqID))
		require.NoError(t, err)
		var finalAnswer string
		for evt := range ch {
			require.Nil(t, evt.Error)
			if evt.Response != nil && !evt.IsPartial && len(evt.Choices) > 0 &&
				evt.Choices[0].Message.Role == model.RoleAssistant && evt.Choices[0].Message.Content != "" {
				finalAnswer = evt.Choices[0].Message.Content
			}
		}
		require.Equal(t, "summary-with-X", finalAnswer)
	})
}

func TestSessionEventIDIndexAndTrackingUnitCoverage(t *testing.T) {
	sess := session.NewSession("a", "u", "s")
	other := session.NewSession("a", "u", "other")
	sess.Events = []event.Event{{ID: "e1"}, {ID: "e2"}}

	var nilIdx *sessionEventIDIndex
	require.True(t, nilIdx.contains(sess, "e1"))
	require.False(t, nilIdx.contains(sess, "missing"))

	idx := newSessionEventIDIndex(sess)
	require.True(t, idx.contains(sess, "e1"))
	require.False(t, idx.contains(sess, "e3"))
	// Incremental append sync.
	sess.Events = append(sess.Events, event.Event{ID: "e3"})
	require.True(t, idx.contains(sess, "e3"))
	// Session truncation triggers clean rebuild.
	sess.Events = []event.Event{{ID: "e1"}}
	require.True(t, idx.contains(sess, "e1"))
	require.False(t, idx.contains(sess, "e3"))
	// Mismatched session falls back to direct scan.
	other.Events = []event.Event{{ID: "o1"}}
	require.True(t, idx.contains(other, "o1"))

	// shouldTrackInitialTurnEvents coverage.
	require.False(t, shouldTrackInitialTurnEvents(nil, nil))
	defaultAg := llmagent.New("def", llmagent.WithInterruptOnUserMessage(false))
	activeAg := llmagent.New("act", llmagent.WithInterruptOnUserMessage(true))
	invDef := agent.NewInvocation(agent.WithInvocationAgent(defaultAg))
	require.False(t, shouldTrackInitialTurnEvents(invDef, defaultAg))
	require.False(t, shouldTrackInitialTurnEvents(invDef, nil))
	require.False(t, shouldTrackInitialTurnEvents(agent.NewInvocation(), (*ralphLoopAgent)(nil)))
	require.False(t, shouldTrackInitialTurnEvents(agent.NewInvocation(), (*candidateSelectorAgent)(nil)))
	require.False(t, shouldTrackInitialTurnEvents(agent.NewInvocation(), &ralphLoopAgent{inner: defaultAg}))
	require.False(t, shouldTrackInitialTurnEvents(agent.NewInvocation(), &candidateSelectorAgent{inner: defaultAg}))
	require.True(t, shouldTrackInitialTurnEvents(agent.NewInvocation(), activeAg))
	require.True(t, shouldTrackInitialTurnEvents(agent.NewInvocation(), &ralphLoopAgent{inner: opaqueInterruptWrapper{inner: activeAg}}))
	require.True(t, shouldTrackInitialTurnEvents(agent.NewInvocation(), &candidateSelectorAgent{inner: opaqueInterruptWrapper{inner: activeAg}}))
	require.True(t, shouldTrackInitialTurnEvents(agent.NewInvocation(), opaqueInterruptWrapper{inner: activeAg}))
}
