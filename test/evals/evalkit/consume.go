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
	"fmt"
	"sort"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// EventRecord is one event observed by the caller of Runner.Run. This is the
// evidence behind mainline 8: it describes what a user of the framework
// actually receives, independently of what the runner stored.
type EventRecord struct {
	Seq                int               `json:"seq"`
	ID                 string            `json:"id,omitempty"`
	Object             string            `json:"object,omitempty"`
	RequestID          string            `json:"requestId,omitempty"`
	InvocationID       string            `json:"invocationId,omitempty"`
	ParentInvocationID string            `json:"parentInvocationId,omitempty"`
	Author             string            `json:"author,omitempty"`
	Branch             string            `json:"branch,omitempty"`
	FilterKey          string            `json:"filterKey,omitempty"`
	IsPartial          bool              `json:"isPartial,omitempty"`
	Done               bool              `json:"done,omitempty"`
	IsCompletion       bool              `json:"isCompletion,omitempty"`
	IsToolCall         bool              `json:"isToolCall,omitempty"`
	ValidContent       bool              `json:"validContent,omitempty"`
	Role               string            `json:"role,omitempty"`
	RunOutcome         string            `json:"runOutcome,omitempty"`
	ToolIDs            []string          `json:"toolIds,omitempty"`
	StateDeltaKeys     []string          `json:"stateDeltaKeys,omitempty"`
	StateDelta         map[string]string `json:"stateDelta,omitempty"`
	HasError           bool              `json:"hasError,omitempty"`
	// TerminalError mirrors event.IsTerminalError: the error ends the run
	// rather than being a recoverable observability event.
	TerminalError bool   `json:"terminalError,omitempty"`
	ErrorType     string `json:"errorType,omitempty"`
	ErrorMessage  string `json:"errorMessage,omitempty"`
	Content       string `json:"content,omitempty"`
}

// Stream is the caller-side record of one consumed event channel.
type Stream struct {
	Events []EventRecord `json:"events"`
	// Err is the terminal error returned by Runner.Run, if any.
	Err error `json:"-"`
	// DrainErr is set when consuming the channel ended abnormally.
	DrainErr error `json:"-"`
}

// Consume reads the event channel to completion and records every event.
//
// It never stops early: an early return leaves the runner blocked on send and
// hides the completion event that mainline 8 asserts on. Callers should use
// Consume instead of a bare range loop whenever delivery itself is under test.
func Consume(events <-chan *event.Event) *Stream {
	stream := &Stream{}
	if events == nil {
		return stream
	}
	for evt := range events {
		if evt == nil {
			continue
		}
		stream.Events = append(stream.Events, recordEvent(len(stream.Events), evt))
	}
	return stream
}

// ConsumeWithError is Consume for call sites that also keep the Run error.
func ConsumeWithError(events <-chan *event.Event, err error) *Stream {
	stream := Consume(events)
	stream.Err = err
	return stream
}

func recordEvent(seq int, evt *event.Event) EventRecord {
	// Event-level fields live on event.Event and stay readable even when the
	// embedded response is nil. Read those first, then guard every promoted
	// Response field.
	rec := EventRecord{
		Seq:                seq,
		ID:                 evt.ID,
		RequestID:          evt.RequestID,
		InvocationID:       evt.InvocationID,
		ParentInvocationID: evt.ParentInvocationID,
		Author:             evt.Author,
		Branch:             evt.Branch,
		FilterKey:          evt.FilterKey,
	}
	// State deltas are independent of the response. Capture them before the
	// nil-response guard so state-only events are never silently dropped.
	if len(evt.StateDelta) > 0 {
		rec.StateDelta = make(map[string]string, len(evt.StateDelta))
		for key, value := range evt.StateDelta {
			rec.StateDeltaKeys = append(rec.StateDeltaKeys, key)
			rec.StateDelta[key] = string(value)
		}
		sort.Strings(rec.StateDeltaKeys)
	}
	if evt.Response == nil {
		return rec
	}
	rec.Object = evt.Object
	rec.IsPartial = evt.IsPartial
	rec.Done = evt.Done
	rec.IsCompletion = evt.IsRunnerCompletion()
	rec.IsToolCall = evt.IsToolCallResponse()
	rec.ValidContent = evt.Response.IsValidContent()
	rec.TerminalError = evt.IsTerminalError()
	if evt.RunOutcome != nil {
		rec.RunOutcome = string(evt.RunOutcome.Status)
	}
	for _, choice := range evt.Choices {
		if rec.Role == "" {
			rec.Role = string(choice.Message.Role)
			if rec.Role == "" {
				rec.Role = string(choice.Delta.Role)
			}
		}
		rec.Content += choice.Message.Content
		rec.Content += choice.Delta.Content
		for _, call := range append(choice.Message.ToolCalls, choice.Delta.ToolCalls...) {
			if call.ID != "" {
				rec.ToolIDs = append(rec.ToolIDs, call.ID)
			}
		}
		if choice.Message.ToolID != "" {
			rec.ToolIDs = append(rec.ToolIDs, choice.Message.ToolID)
		} else if choice.Delta.ToolID != "" {
			rec.ToolIDs = append(rec.ToolIDs, choice.Delta.ToolID)
		}
	}
	if evt.Response != nil && evt.Response.Error != nil {
		rec.HasError = true
		rec.ErrorType = evt.Response.Error.Type
		rec.ErrorMessage = evt.Response.Error.Message
	}
	return rec
}

// Completions returns the completion events in arrival order.
func (s *Stream) Completions() []EventRecord {
	if s == nil {
		return nil
	}
	var out []EventRecord
	for _, evt := range s.Events {
		if evt.IsCompletion {
			out = append(out, evt)
		}
	}
	return out
}

// Errors returns events that carry an error.
func (s *Stream) Errors() []EventRecord {
	if s == nil {
		return nil
	}
	var out []EventRecord
	for _, evt := range s.Events {
		if evt.HasError {
			out = append(out, evt)
		}
	}
	return out
}

// Terminal derives the caller-observed terminal state from the stream.
//
// A terminal error only fails the run when it is not followed by a successful
// final assistant answer. This mirrors Runner's recovery behavior: an agent may
// emit an error and then recover before the clean completion. A run without a
// completion is error only when it ended on a terminal error.
func (s *Stream) Terminal() Terminal {
	if s == nil {
		return TerminalIncomplete
	}
	terminalError := false
	flowError := false
	recovered := false
	for _, evt := range s.Events {
		if evt.IsPartial {
			continue
		}
		if evt.TerminalError {
			terminalError = true
			recovered = false
			if evt.ErrorType == string(model.ErrorTypeFlowError) {
				flowError = true
			}
			continue
		}
		if evt.IsAssistantFinal() {
			recovered = true
		}
	}
	completions := s.Completions()
	if len(completions) == 0 {
		if terminalError {
			return TerminalError
		}
		return TerminalIncomplete
	}
	last := completions[len(completions)-1]
	switch last.RunOutcome {
	case string(event.RunOutcomeStatusCancelled):
		return TerminalCanceled
	case string(event.RunOutcomeStatusTimedOut):
		return TerminalTimedOut
	}
	if last.HasError {
		return TerminalError
	}
	if terminalError && (!recovered || flowError) {
		return TerminalError
	}
	return TerminalCompleted
}

// IsAssistantFinal reports whether the record is a complete assistant answer.
func (e EventRecord) IsAssistantFinal() bool {
	return e.Done && !e.IsPartial && !e.IsCompletion && !e.IsToolCall &&
		e.ValidContent && !e.HasError && e.Role == string(model.RoleAssistant)
}

// Content returns the concatenated final assistant text. Tool results and
// progress events are not assistant output.
func (s *Stream) Content() string {
	if s == nil {
		return ""
	}
	var b strings.Builder
	for _, evt := range s.Events {
		if evt.IsAssistantFinal() {
			b.WriteString(evt.Content)
		}
	}
	return b.String()
}

// ConsumeContext is Consume with cancellation support for channels that may
// never close. DrainErr records why consuming stopped.
func ConsumeContext(ctx context.Context, events <-chan *event.Event) *Stream {
	stream := &Stream{}
	if events == nil {
		return stream
	}
	for {
		select {
		case <-ctx.Done():
			stream.DrainErr = ctx.Err()
			return stream
		case evt, ok := <-events:
			if !ok {
				return stream
			}
			if evt == nil {
				continue
			}
			stream.Events = append(stream.Events, recordEvent(len(stream.Events), evt))
		}
	}
}

// SessionEventIDs returns the IDs of events stored in a session. Partial
// events are included because a partial carrying a state delta is persistable.
func SessionEventIDs(sess *session.Session) []string {
	if sess == nil {
		return nil
	}
	events := sess.GetEvents()
	out := make([]string, 0, len(events))
	for i := range events {
		out = append(out, events[i].ID)
	}
	return out
}

// MissingSessionEvents returns the IDs of caller events that the session
// history must contain. For ordinary final assistant messages it also verifies
// the stored body, so an event with the right ID but different text cannot
// satisfy persistence. History and state are separate outcomes: only complete
// events with valid content enter Session.Events; state deltas are merged into
// Session.State by every backend, including for events that never enter the
// history list.
func (s *Stream) MissingSessionEvents(sess *session.Session) []string {
	if s == nil {
		return nil
	}
	stored := make(map[string]struct{})
	for _, id := range SessionEventIDs(sess) {
		stored[id] = struct{}{}
	}
	var missing []string
	for _, evt := range s.Events {
		if !ExpectsHistory(evt) || evt.ID == "" {
			continue
		}
		if _, ok := stored[evt.ID]; !ok {
			missing = append(missing, evt.ID)
			continue
		}
		if !evt.IsAssistantFinal() {
			continue
		}
		// ID retention alone is not enough: the next turn reads the stored
		// body, so a wrong body is a persistence failure.
		storedText := strings.TrimSpace(strings.Join(sessionEventAnswerBodies(sess, evt.ID), ""))
		if want := strings.TrimSpace(evt.Content); storedText != want {
			missing = append(missing,
				fmt.Sprintf("%s: stored assistant text %q != %q", evt.ID, storedText, want))
		}
	}
	return missing
}

// ExpectsHistory reports whether the session history must contain the event.
// This mirrors the in-memory backend: only complete events with valid content
// are appended. A completion carrying final content qualifies; a bare
// completion or a state-only event does not.
func ExpectsHistory(evt EventRecord) bool {
	// Graph observability/completion snapshots are visible to the caller but
	// the runner intentionally keeps them out of session history.
	if strings.HasPrefix(evt.Object, "graph.") || evt.IsCompletion {
		// Completion identity may differ after the runner clones the event for
		// persistence; completion retention is checked by content separately.
		return false
	}
	return !evt.IsPartial && evt.ValidContent
}

// ExpectsStateDelta reports whether the event must update Session.State.
func ExpectsStateDelta(evt EventRecord) bool {
	return len(evt.StateDelta) > 0
}

// UnexpectedSessionPartial returns the IDs of partial events that reached the
// session history. Streaming chunks must never be stored, even when they also
// carry a state delta: the delta is merged into Session.State separately.
func UnexpectedSessionPartial(sess *session.Session) []string {
	if sess == nil {
		return nil
	}
	var partial []string
	for _, evt := range sess.GetEvents() {
		if evt.IsPartial {
			partial = append(partial, evt.ID)
		}
	}
	return partial
}

// DescribeStream renders a compact event sequence for failure messages.
func (s *Stream) DescribeStream(limit int) string {
	if s == nil {
		return "<nil stream>"
	}
	var parts []string
	for i, evt := range s.Events {
		if limit > 0 && i >= limit {
			parts = append(parts, "...")
			break
		}
		name := evt.Object
		if name == "" {
			name = "response"
		}
		marker := ""
		if evt.IsCompletion {
			marker = "!"
		}
		if evt.HasError {
			marker += "E"
		}
		if evt.IsPartial {
			marker += "~"
		}
		parts = append(parts, fmt.Sprintf("%s%s", name, marker))
	}
	return strings.Join(parts, ",")
}
