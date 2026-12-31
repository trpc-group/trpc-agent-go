//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"context"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestRecordEventToleratesNilResponse(t *testing.T) {
	evt := &event.Event{ID: "evt-1", RequestID: "req-1", Author: "a"}
	rec := recordEvent(0, evt)
	if rec.ID != "evt-1" || rec.RequestID != "req-1" || rec.Object != "" || rec.IsPartial {
		t.Fatalf("unexpected record: %+v", rec)
	}
}

func TestTerminalIgnoresRecoverableErrors(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{
			ID: "graph-node-error",
			Response: &model.Response{
				Object: "graph.node.error",
				Done:   false,
				Error:  &model.ResponseError{Type: model.ErrorTypeFlowError, Message: "retryable"},
			},
		}),
		recordEvent(1, assistantEvent("ok")),
		recordEvent(2, completionEvent("")),
	}}
	if got := stream.Terminal(); got != TerminalCompleted {
		t.Fatalf("recoverable error must not fail the run, got %s", got)
	}
}

func TestTerminalRejectsLateAnswerAfterFlowError(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, terminalErrorEvent("first attempt failed")),
		recordEvent(1, assistantEvent("recovered")),
		recordEvent(2, completionEvent("")),
	}}
	if got := stream.Terminal(); got != TerminalError {
		t.Fatalf("a flow error must stay terminal even if a late answer follows, got %s", got)
	}
}

func TestTerminalRecoversAfterAPIError(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, apiErrorEvent("transient upstream")),
		recordEvent(1, assistantEvent("recovered")),
		recordEvent(2, completionEvent("")),
	}}
	if got := stream.Terminal(); got != TerminalCompleted {
		t.Fatalf("a same-invocation answer after an API error must complete, got %s", got)
	}
}

func TestTerminalReportsTerminalErrorWithoutCompletion(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, terminalErrorEvent("boom")),
	}}
	if got := stream.Terminal(); got != TerminalError {
		t.Fatalf("terminal error without completion must be error, got %s", got)
	}
}

func TestTerminalReportsModelAPIError(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{
			ID: "api-error",
			Response: &model.Response{
				Object: model.ObjectTypeChatCompletion,
				Done:   true,
				Error:  &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "provider down"},
			},
		}),
		recordEvent(1, completionEvent("")),
	}}
	if got := stream.Terminal(); got != TerminalError {
		t.Fatalf("model API error without a successful answer must be terminal, got %s", got)
	}
}

// TestHistoryAndStateAreSeparateOutcomes uses the real in-memory service: a
// partial with state delta must update Session.State and must not enter
// Session.Events. Completion history follows valid content, not state delta.
func TestHistoryAndStateAreSeparateOutcomes(t *testing.T) {
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	defer func() { _ = svc.Close() }()
	key := session.Key{AppName: "app", UserID: "u", SessionID: "s"}
	sess, err := svc.CreateSession(ctx, key, session.StateMap{})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	userMessage := &event.Event{
		ID: "user-1",
		Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewUserMessage("hi")}},
		},
	}
	if err := svc.AppendEvent(ctx, sess, userMessage); err != nil {
		t.Fatalf("append user message: %v", err)
	}
	partial := &event.Event{
		ID: "partial-state",
		Response: &model.Response{
			IsPartial: true,
			Choices:   []model.Choice{{Delta: model.Message{Content: "chunk"}}},
		},
		StateDelta: map[string][]byte{"state.partial": []byte(`"partial"`)},
	}
	if err := svc.AppendEvent(ctx, sess, partial); err != nil {
		t.Fatalf("append partial: %v", err)
	}
	stateOnlyCompletion := &event.Event{
		ID: "completion-state",
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
		StateDelta: map[string][]byte{"state.completion": []byte(`"completion"`)},
	}
	if err := svc.AppendEvent(ctx, sess, stateOnlyCompletion); err != nil {
		t.Fatalf("append state completion: %v", err)
	}
	contentCompletion := &event.Event{
		ID: "completion-content",
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage("final"),
			}},
		},
	}
	if err := svc.AppendEvent(ctx, sess, contentCompletion); err != nil {
		t.Fatalf("append content completion: %v", err)
	}

	fresh, err := svc.GetSession(ctx, key)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if value, ok := fresh.GetState("state.partial"); !ok || string(value) != `"partial"` {
		t.Fatalf("partial state delta not applied: %q %v", value, ok)
	}
	if value, ok := fresh.GetState("state.completion"); !ok || string(value) != `"completion"` {
		t.Fatalf("completion state delta not applied: %q %v", value, ok)
	}
	history := SessionEventIDs(fresh)
	if containsID(history, partial.ID) {
		t.Fatalf("partial event must not enter history: %v", history)
	}
	if containsID(history, stateOnlyCompletion.ID) {
		t.Fatalf("bare completion must not enter history: %v", history)
	}
	if !containsID(history, contentCompletion.ID) {
		t.Fatalf("completion with content must enter history: %v", history)
	}
	if partials := UnexpectedSessionPartial(fresh); len(partials) != 0 {
		t.Fatalf("no partial should be stored: %v", partials)
	}

	stream := &Stream{Events: []EventRecord{
		recordEvent(0, partial),
		recordEvent(1, stateOnlyCompletion),
		recordEvent(2, contentCompletion),
	}}
	for _, result := range AssertSessionMatchesStream(stream, fresh) {
		if !result.Passed {
			t.Fatalf("assertion %s failed: %+v", result.Name, result)
		}
	}
}

// TestCollectorAndStreamAgreeOnRecovery pins the same sequence through both
// observation paths so they cannot disagree about recovered runs.
func TestCollectorAndStreamAgreeOnRecovery(t *testing.T) {
	sequences := []struct {
		name   string
		events []*event.Event
		want   Terminal
	}{
		{
			name: "flow error then late answer",
			events: []*event.Event{
				terminalErrorEvent("first attempt failed"),
				assistantEvent("recovered"),
				completionEvent(""),
			},
			want: TerminalError,
		},
		{
			name: "api error then answer",
			events: []*event.Event{
				apiErrorEvent("transient upstream"),
				assistantEvent("recovered"),
				completionEvent(""),
			},
			want: TerminalCompleted,
		},
		{
			name: "error then bare completion",
			events: []*event.Event{
				terminalErrorEvent("boom"),
				completionEvent(""),
			},
			want: TerminalError,
		},
	}
	for _, tc := range sequences {
		t.Run(tc.name, func(t *testing.T) {
			collector, err := NewCollector("agree")
			if err != nil {
				t.Fatal(err)
			}
			var records []EventRecord
			for i, evt := range tc.events {
				records = append(records, recordEvent(i, evt))
				if _, err := collector.onEvent(context.Background(), nil, evt); err != nil {
					t.Fatalf("collector onEvent: %v", err)
				}
			}
			if got := (&Stream{Events: records}).Terminal(); got != tc.want {
				t.Fatalf("stream terminal = %s, want %s", got, tc.want)
			}
			if got := collector.Snapshot().Terminal; got != tc.want {
				t.Fatalf("collector terminal = %s, want %s", got, tc.want)
			}
		})
	}
}

func containsID(ids []string, id string) bool {
	for _, value := range ids {
		if value == id {
			return true
		}
	}
	return false
}

func assistantEvent(text string) *event.Event {
	return &event.Event{
		ID: "assistant-" + text,
		Response: &model.Response{
			Object: model.ObjectTypeChatCompletion,
			Done:   true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage(text),
			}},
		},
	}
}

func terminalErrorEvent(message string) *event.Event {
	return &event.Event{
		ID: "terminal-error-" + message,
		Response: &model.Response{
			Object: model.ObjectTypeError,
			Done:   true,
			Error:  &model.ResponseError{Type: model.ErrorTypeFlowError, Message: message},
		},
	}
}

func apiErrorEvent(message string) *event.Event {
	return &event.Event{
		ID: "api-error-" + message,
		Response: &model.Response{
			Object: model.ObjectTypeError,
			Done:   true,
			Error:  &model.ResponseError{Type: model.ErrorTypeAPIError, Message: message},
		},
	}
}

func completionEvent(outcome string) *event.Event {
	evt := &event.Event{
		ID: "completion",
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
	}
	if outcome != "" {
		evt.RunOutcome = &event.RunOutcome{Status: event.RunOutcomeStatus(outcome)}
	}
	return evt
}
