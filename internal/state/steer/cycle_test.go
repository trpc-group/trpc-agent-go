//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package steer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func activeSteerQueue() (*agent.Invocation, *Queue) {
	inv := agent.NewInvocation()
	q := NewQueue()
	Attach(inv, q)
	EnableInterrupt(inv)
	return inv, q
}

func TestBeginModelStatuses(t *testing.T) {
	t.Run("disabled or unattached", func(t *testing.T) {
		for _, attached := range []bool{false, true} {
			t.Run(fmt.Sprint(attached), func(t *testing.T) {
				inv := agent.NewInvocation()
				q := NewQueue()
				if attached {
					Attach(inv, q)
				}
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				c, status, err := BeginModel(inv, cancel)
				require.NoError(t, err)
				require.Equal(t, BeginReady, status)
				require.Nil(t, c)
				require.True(t, c.Accept())
				require.False(t, c.Interrupted())
				c.End()
				require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
				require.NoError(t, ctx.Err())
			})
		}
	})

	t.Run("pending closed failed", func(t *testing.T) {
		inv, q := activeSteerQueue()
		require.True(t, q.Enqueue(model.NewUserMessage("Q2")))
		c, status, err := BeginModel(inv, func(error) { t.Error("unregistered cancel called") })
		require.NoError(t, err)
		require.Equal(t, BeginPending, status)
		require.Nil(t, c)

		require.Len(t, q.Drain(), 1)
		require.True(t, q.CloseIfEmpty())
		c, status, err = BeginModel(inv, func(error) { t.Error("closed cancel called") })
		require.NoError(t, err)
		require.Equal(t, BeginClosed, status)
		require.Nil(t, c)

		inv2, _ := activeSteerQueue()
		cause := errors.New("persist failed")
		Fail(inv2, cause)
		c, status, err = BeginModel(inv2, func(error) { t.Error("failed cancel called") })
		require.ErrorIs(t, err, cause)
		require.Equal(t, BeginFailed, status)
		require.Nil(t, c)
	})
}

func TestCycleAdmissionRaces(t *testing.T) {
	for i := 0; i < 300; i++ {
		inv, q := activeSteerQueue()
		ctx, cancel := context.WithCancelCause(context.Background())
		c, status, err := BeginModel(inv, cancel)
		require.NoError(t, err)
		require.Equal(t, BeginReady, status)
		var accepted bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); q.Enqueue(model.NewUserMessage("Q2")) }()
		go func() { defer wg.Done(); accepted = c.Accept() }()
		wg.Wait()
		require.NotEqual(t, accepted, c.Interrupted())
		if accepted {
			require.NoError(t, ctx.Err())
		} else {
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.ErrorIs(t, context.Cause(ctx), ErrPreempted)
		}
		c.End()
		cancel(nil)
	}
}

func TestBeginModelAndEnqueueRace(t *testing.T) {
	for i := 0; i < 300; i++ {
		inv, q := activeSteerQueue()
		ctx, cancel := context.WithCancelCause(context.Background())
		var (
			c      *Cycle
			status BeginStatus
			err    error
		)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); q.Enqueue(model.NewUserMessage("Q2")) }()
		go func() { defer wg.Done(); c, status, err = BeginModel(inv, cancel) }()
		wg.Wait()
		require.NoError(t, err)
		switch status {
		case BeginPending:
			require.Nil(t, c)
			require.NoError(t, ctx.Err())
		case BeginReady:
			require.NotNil(t, c)
			require.True(t, c.Interrupted())
			require.ErrorIs(t, context.Cause(ctx), ErrPreempted)
			c.End()
		default:
			t.Fatalf("unexpected status: %v", status)
		}
		cancel(nil)
	}
}

func TestCloseIfEmptyAndEnqueueRace(t *testing.T) {
	for i := 0; i < 300; i++ {
		inv, q := activeSteerQueue()
		var enqueued, closed bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); enqueued = q.Enqueue(model.NewUserMessage("Q2")) }()
		go func() { defer wg.Done(); closed = CloseIfEmpty(inv) }()
		wg.Wait()
		require.NotEqual(t, enqueued, closed)
		if enqueued {
			require.Len(t, q.Drain(), 1)
			require.True(t, CloseIfEmpty(inv))
		}
		require.False(t, q.Enqueue(model.NewUserMessage("late")))
	}
}

func TestCycleIsolationAndDiscard(t *testing.T) {
	inv, q := activeSteerQueue()
	ctx1, cancel1 := context.WithCancelCause(context.Background())
	defer cancel1(nil)
	old, status, err := BeginModel(inv, cancel1)
	require.NoError(t, err)
	require.Equal(t, BeginReady, status)

	require.True(t, q.Enqueue(model.NewUserMessage("discard")))
	require.Len(t, q.Discard(), 1)
	require.True(t, old.Interrupted())
	require.ErrorIs(t, context.Cause(ctx1), ErrPreempted)
	old.End()

	ctx2, cancel2 := context.WithCancelCause(context.Background())
	defer cancel2(nil)
	next, status, err := BeginModel(inv, cancel2)
	require.NoError(t, err)
	require.Equal(t, BeginReady, status)

	// Stale cycle operations must not affect or clear the newer cycle.
	old.End()
	require.False(t, old.Accept())
	require.NoError(t, ctx2.Err())
	require.False(t, next.Interrupted())

	require.True(t, q.Enqueue(model.NewUserMessage("new")))
	require.True(t, next.Interrupted())
	require.ErrorIs(t, context.Cause(ctx2), ErrPreempted)
	next.End()
}

func TestBorrowedQueueLeavesCloseOpenWhenActive(t *testing.T) {
	owner, q := activeSteerQueue()
	borrower := agent.NewInvocation()
	AttachBorrowed(borrower, q)

	require.True(t, CloseIfEmpty(borrower))
	Close(borrower)
	require.True(t, q.Enqueue(model.NewUserMessage("next iteration")))
	require.Len(t, Drain(owner), 1)
	require.True(t, CloseIfEmpty(owner))
	require.False(t, q.Enqueue(model.NewUserMessage("late")))
}

func TestQueueInvocationIsolation(t *testing.T) {
	first, firstQueue := activeSteerQueue()
	second, _ := activeSteerQueue()
	firstCtx, firstCancel := context.WithCancelCause(context.Background())
	defer firstCancel(nil)
	secondCtx, secondCancel := context.WithCancelCause(context.Background())
	defer secondCancel(nil)

	a, _, err := BeginModel(first, firstCancel)
	require.NoError(t, err)
	b, _, err := BeginModel(second, secondCancel)
	require.NoError(t, err)
	defer a.End()
	defer b.End()

	require.False(t, Enabled(first.Clone()))
	require.True(t, Enabled(first.View()))
	require.True(t, firstQueue.Enqueue(model.NewUserMessage("only first")))
	require.ErrorIs(t, context.Cause(firstCtx), ErrPreempted)
	require.NoError(t, secondCtx.Err())
	require.True(t, a.Interrupted())
	require.False(t, b.Interrupted())
}

func TestFailCancelsActiveCycleWithoutMarkingInterrupted(t *testing.T) {
	inv, _ := activeSteerQueue()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	failure := errors.New("plugin failed")
	c, status, err := BeginModel(inv, func(cause error) {
		// Cancellation runs outside the queue mutex so Err(inv) must not deadlock.
		require.ErrorIs(t, Err(inv), failure)
		require.ErrorIs(t, cause, failure)
		cancel(cause)
	})
	require.NoError(t, err)
	require.Equal(t, BeginReady, status)
	defer c.End()

	Fail(inv, failure)
	Fail(inv, errors.New("second failure"))
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.ErrorIs(t, context.Cause(ctx), failure)
	require.NotErrorIs(t, context.Cause(ctx), ErrPreempted)
	require.ErrorIs(t, Err(inv), failure)
	require.False(t, c.Interrupted())
	require.False(t, c.Accept())
}

func TestEnqueueClonesMutableMessageFields(t *testing.T) {
	q := NewQueue()
	text := "original"
	imgBytes := []byte{1, 2, 3}
	audBytes := []byte{4, 5}
	vidBytes := []byte{6, 7}
	fileBytes := []byte{8, 9}
	msg := model.Message{
		Role:    model.RoleUser,
		Content: "hello",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &text},
			{Type: model.ContentTypeImage, Image: &model.Image{Data: imgBytes, Format: "png"}},
			{Type: model.ContentTypeAudio, Audio: &model.Audio{Data: audBytes, Format: "wav"}},
			{Type: model.ContentTypeVideo, Video: &model.Video{Data: vidBytes, Format: "mp4"}},
			{Type: model.ContentTypeFile, File: &model.File{Name: "a.bin", Data: fileBytes}},
		},
	}
	require.True(t, q.Enqueue(msg))

	// Mutate caller-owned buffers after enqueue.
	text = "mutated"
	imgBytes[0] = 99
	audBytes[0] = 99
	vidBytes[0] = 99
	fileBytes[0] = 99
	msg.ContentParts[0].Text = nil

	drained := q.Drain()
	require.Len(t, drained, 1)
	require.NotNil(t, drained[0].ContentParts[0].Text)
	require.Equal(t, "original", *drained[0].ContentParts[0].Text)
	require.Equal(t, []byte{1, 2, 3}, drained[0].ContentParts[1].Image.Data)
	require.Equal(t, []byte{4, 5}, drained[0].ContentParts[2].Audio.Data)
	require.Equal(t, []byte{6, 7}, drained[0].ContentParts[3].Video.Data)
	require.Equal(t, []byte{8, 9}, drained[0].ContentParts[4].File.Data)
}

type testInterruptSupportAgent struct {
	agent.Agent
	enabled bool
}

func (a testInterruptSupportAgent) InterruptOnUserMessageEnabled() bool { return a.enabled }

type testNoInterruptAgent struct{ agent.Agent }

func TestInitialInputVerifierAndAgentSupportAndCloneEdgeCases(t *testing.T) {
	// ErrPreempted unwraps to context.Canceled for net/http and SDK compatibility.
	require.ErrorIs(t, ErrPreempted, ErrPreempted)
	require.ErrorIs(t, ErrPreempted, context.Canceled)
	require.Equal(t, "model generation interrupted by queued user message", ErrPreempted.Error())

	// AgentEnablesInterrupt
	require.False(t, AgentEnablesInterrupt(nil))
	require.False(t, AgentEnablesInterrupt(testNoInterruptAgent{}))
	require.False(t, AgentEnablesInterrupt(testInterruptSupportAgent{enabled: false}))
	require.True(t, AgentEnablesInterrupt(testInterruptSupportAgent{enabled: true}))

	// EnableInterrupt / Fail / Err / Cycle nil guards
	EnableInterrupt(nil)
	EnableInterrupt(agent.NewInvocation())
	Fail(nil, errors.New("ignored"))
	Fail(agent.NewInvocation(), nil)
	require.Nil(t, Err(nil))
	var nilCycle *Cycle
	require.True(t, nilCycle.Accept())
	require.False(t, nilCycle.Interrupted())
	require.False(t, nilCycle.EndInterrupted())
	nilCycle.End()

	// InitialInputVerifier lifecycle
	AttachInitialInputVerifier(nil, func() error { return nil })
	AttachInitialInputVerifier(agent.NewInvocation(), nil)
	CopyInitialInputVerifier(nil, agent.NewInvocation())
	CopyInitialInputVerifier(agent.NewInvocation(), nil)
	require.NoError(t, VerifyInitialInputs(nil))

	src := agent.NewInvocation()
	dst := agent.NewInvocation()
	require.NoError(t, VerifyInitialInputs(src))
	CopyInitialInputVerifier(src, dst)
	require.NoError(t, VerifyInitialInputs(dst))

	wantErr := errors.New("corrupted initial history")
	AttachInitialInputVerifier(src, func() error { return wantErr })
	require.ErrorIs(t, VerifyInitialInputs(src), wantErr)
	CopyInitialInputVerifier(src, dst)
	require.ErrorIs(t, VerifyInitialInputs(dst), wantErr)

	// Full cloneMessage coverage for ContentRef, ToolCalls, and ProviderData.
	idx := 2
	args := []byte(`{"a":1}`)
	payload := []byte(`{"p":true}`)
	msg := model.Message{
		Role: model.RoleAssistant,
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeFile, ContentRef: &model.ContentRef{ArtifactRef: "artifact://x@0"}},
		},
		ToolCalls: []model.ToolCall{{
			ID:          "tc-1",
			Type:        "function",
			Index:       &idx,
			Function:    model.FunctionDefinitionParam{Name: "work", Arguments: args},
			ExtraFields: map[string]any{"k": "v"},
		}},
		ProviderData: &model.ProviderData{Protocol: "proto", Model: "m", Payload: payload},
	}
	cloned := CloneMessage(msg)
	args[0] = 'X'
	idx = 9
	payload[0] = 'Z'
	msg.ContentParts[0].ContentRef.ArtifactRef = "mutated"
	msg.ToolCalls[0].ExtraFields["k"] = "mutated"

	require.Equal(t, "artifact://x@0", cloned.ContentParts[0].ContentRef.ArtifactRef)
	require.Equal(t, `{"a":1}`, string(cloned.ToolCalls[0].Function.Arguments))
	require.Equal(t, 2, *cloned.ToolCalls[0].Index)
	require.Equal(t, "v", cloned.ToolCalls[0].ExtraFields["k"])
	require.Equal(t, `{"p":true}`, string(cloned.ProviderData.Payload))
}

func TestCloneResponseAndEventIsolation(t *testing.T) {
	require.Nil(t, CloneResponse(nil))
	require.Nil(t, CloneResponseError(nil))
	require.Nil(t, CloneEventPreservingID(nil))
	require.Nil(t, cloneExtraFields(nil))
	require.Nil(t, cloneExtraFieldsMap(nil, nil))

	// Nil vs empty Choices preservation.
	nilChoices := CloneResponse(&model.Response{ID: "nil-choices", Done: true})
	require.Nil(t, nilChoices.Choices)
	emptyChoices := CloneResponse(&model.Response{ID: "empty-choices", Choices: []model.Choice{}, Done: true})
	require.NotNil(t, emptyChoices.Choices)
	require.Empty(t, emptyChoices.Choices)

	// Container ExtraFields deep copy + typed nil + cycle + opaque struct/mutex preservation.
	type lockedState struct {
		mu    sync.Mutex
		Label string
	}
	lockedPtr := &lockedState{Label: "keep-ref"}
	cyclicMap := map[string]any{"name": "cycle"}
	cyclicMap["self"] = cyclicMap
	cyclicAny := make([]any, 1)
	cyclicAny[0] = cyclicAny
	type strMap map[string]string
	sm := strMap{"a": "1"}
	var nilStrMap strMap
	sharedMap := strMap{"x": "y"}
	sharedSlice := []int{3, 4}
	var nilRaw json.RawMessage
	var nilBytes []byte
	var nilStrings []string
	var nilAny []any
	var nilInts []int
	arrWithSlice := [2][]int{{1, 2}, {3, 4}}
	arrPlain := [2]int{7, 8}
	var nilIfaceSlice = []any{nil, "s"}

	extra := map[string]any{
		"nilVal":        nil,
		"score":         0.5,
		"raw":           json.RawMessage(`{"k":1}`),
		"nilRaw":        nilRaw,
		"bytes":         []byte("opaque"),
		"nilBytes":      nilBytes,
		"tags":          []string{"a", "b"},
		"emptyTags":     []string{},
		"nilTags":       nilStrings,
		"emptyAny":      []any{},
		"nilAny":        nilAny,
		"nilIface":      nilIfaceSlice,
		"cyclicMap":     cyclicMap,
		"cyclicAny":     cyclicAny,
		"strMap":        sm,
		"nilStrMap":     nilStrMap,
		"sharedMap1":    sharedMap,
		"sharedMap2":    sharedMap,
		"sharedSlice1":  sharedSlice,
		"sharedSlice2":  sharedSlice,
		"emptyInts":     make([]int, 0),
		"nilInts":       nilInts,
		"arrWithSlice":  arrWithSlice,
		"arrPlain":      arrPlain,
		"lockedPtr":     lockedPtr,
		"nestedTypedIn": map[string][]int{"k": {9}},
	}
	reason := "tool_calls"
	param := "p1"
	code := "c1"
	rsp := &model.Response{
		ID:   "resp-1",
		Done: true,
		Choices: []model.Choice{{
			FinishReason: &reason,
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:          "tc-1",
					Type:        "function",
					Function:    model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"x":1}`)},
					ExtraFields: extra,
				}},
			},
		}},
		Error: &model.ResponseError{
			Type:    model.ErrorTypeAPIError,
			Message: "err",
			Param:   &param,
			Code:    &code,
		},
	}

	cloned := CloneResponse(rsp)
	// Mutate clone and verify original stays untouched.
	*cloned.Choices[0].FinishReason = "stop"
	*cloned.Error.Param = "p2"
	*cloned.Error.Code = "c2"
	cloned.Choices[0].Message.ToolCalls[0].Function.Arguments[0] = 'X'
	got := cloned.Choices[0].Message.ToolCalls[0].ExtraFields
	got["raw"].(json.RawMessage)[0] = 'X'
	got["bytes"].([]byte)[0] = 'X'
	got["tags"].([]string)[0] = "z"
	got["cyclicMap"].(map[string]any)["name"] = "changed"
	got["strMap"].(strMap)["a"] = "2"
	got["sharedSlice1"].([]int)[0] = 99
	got["arrWithSlice"].([2][]int)[0][0] = 88
	got["nestedTypedIn"].(map[string][]int)["k"][0] = 77

	require.Equal(t, "tool_calls", *rsp.Choices[0].FinishReason)
	require.Equal(t, "p1", *rsp.Error.Param)
	require.Equal(t, "c1", *rsp.Error.Code)
	require.Equal(t, `{"x":1}`, string(rsp.Choices[0].Message.ToolCalls[0].Function.Arguments))
	require.Equal(t, `{"k":1}`, string(extra["raw"].(json.RawMessage)))
	require.Equal(t, []byte("opaque"), extra["bytes"].([]byte))
	require.Equal(t, []string{"a", "b"}, extra["tags"].([]string))
	require.Equal(t, "cycle", cyclicMap["name"])
	require.Equal(t, "1", sm["a"])
	require.Equal(t, 3, sharedSlice[0])
	require.Equal(t, 1, arrWithSlice[0][0])
	require.Equal(t, 9, extra["nestedTypedIn"].(map[string][]int)["k"][0])
	// Opaque pointer with sync.Mutex must be preserved by reference.
	require.Same(t, lockedPtr, got["lockedPtr"].(*lockedState))
	// Typed nil containers preserved.
	gotNilTags, ok := got["nilTags"].([]string)
	require.True(t, ok)
	require.Nil(t, gotNilTags)
	gotNilMap, ok := got["nilStrMap"].(strMap)
	require.True(t, ok)
	require.Nil(t, gotNilMap)
	gotNilInts, ok := got["nilInts"].([]int)
	require.True(t, ok)
	require.Nil(t, gotNilInts)
	require.Empty(t, got["emptyInts"].([]int))
	require.Equal(t, [2]int{7, 8}, got["arrPlain"].([2]int))

	// CloneEventPreservingID preserves ID, deep-clones Response, and clones ParentMetadata.
	evt := event.NewResponseEvent("inv-1", "a", rsp)
	evt.ID = "evt-keep"
	evt.ParentMetadata = &event.ParentInvocationMetadata{TriggerName: "root"}
	clonedEvt := CloneEventPreservingID(evt)
	require.Equal(t, "evt-keep", clonedEvt.ID)
	require.NotSame(t, evt.ParentMetadata, clonedEvt.ParentMetadata)
	clonedEvt.ParentMetadata.TriggerName = "mut"
	require.Equal(t, "root", evt.ParentMetadata.TriggerName)
	clonedEvt.Response.Choices[0].Message.ToolCalls[0].Function.Arguments[0] = 'Z'
	require.Equal(t, `{"x":1}`, string(evt.Response.Choices[0].Message.ToolCalls[0].Function.Arguments))
}

func BenchmarkCloneResponse(b *testing.B) {
	rsp := &model.Response{
		ID:     "resp-bench",
		Object: model.ObjectTypeChatCompletion,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:       "call-1",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{"city":"shenzhen"}`)},
					ExtraFields: map[string]any{
						"score":  0.95,
						"tags":   []string{"a", "b"},
						"nested": map[string]any{"k": "v", "ids": []any{1.0, 2.0}},
					},
				}},
			},
		}},
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = CloneResponse(rsp)
	}
}
