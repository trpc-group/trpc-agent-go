//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summary

import (
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/videoref"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// The cutoff, text and selectors are published together. The temporary
// session contains only this scope's delta and possibly a previous summary.
func (in summaryInput) result(
	sessionID, text string, end *session.SummaryBoundary, prev previousSummary,
) *session.Summary {
	next := &session.Summary{
		Summary: text, UpdatedAt: end.CutoffTime(), Boundary: end, VideoRefs: prev.videoRefs,
	}
	if !in.hasDelta || end == nil {
		return next
	}
	scope := summaryview.VideoScope(in.ctx, sessionID, end.FilterKey)
	candidates := coveredVideoSources(in.session.Events, end, scope)
	if len(candidates) == 0 {
		return next
	}
	// A stored attachment may have been suppressed by request filtering or
	// ForceClean. Conversely, a transient callback cannot create a source.
	visible, hasView := summaryview.VideoSources(in.ctx, sessionID)
	seen := make(map[session.VideoReference]bool, len(prev.videoRefs))
	for _, id := range prev.videoRefs {
		seen[id] = true
	}
	for _, src := range candidates {
		if !seen[src.Reference] && (!hasView || visible[src.Source] || src.outsideRequest) {
			next.VideoRefs = append(next.VideoRefs, src.Reference)
			seen[src.Reference] = true
		}
	}
	return next
}

type coveredSource struct {
	videoref.Source
	outsideRequest bool
}

// Match both boundaries in the same stored delta. A missing snapshot or
// legacy timestamp-only cutoff cannot establish that an event is new.
func videoSummaryWindow(
	events []event.Event, end *session.SummaryBoundary, snapshot summaryview.Boundary,
) ([]event.Event, int) {
	if end.LastEventID == "" {
		return events, -1
	}
	// The summary can leave recent events in the tail, including the
	// snapshot marker. Locate both markers before slicing the covered prefix.
	last, through := -1, -1
	for i := range events {
		e := &events[i]
		if snapshot.EventID != "" && e.ID == snapshot.EventID && e.Timestamp.Equal(snapshot.Timestamp) {
			through = i
		}
		if e.ID == end.LastEventID && e.Timestamp.Equal(end.CutoffAt) {
			last = i
		}
		if last >= 0 && (snapshot.EventID == "" || through >= 0) {
			break
		}
	}
	return events[:last+1], through
}

func coveredVideoSources(
	events []event.Event, end *session.SummaryBoundary, scope summaryview.ProjectionScope,
) []coveredSource {
	events, through := videoSummaryWindow(events, end, scope.Through)
	var out []coveredSource
	for i := range events {
		e := &events[i]
		// Legacy time-only windows retain equal timestamps in the tail.
		if e.Response == nil || (end.LastEventID == "" && !e.Timestamp.Before(end.CutoffAt)) {
			continue
		}
		for _, c := range e.Choices {
			videoref.Visit(c.Message, func(id session.VideoReference) {
				// A full-session summary may also cover unrelated branches.
				otherBranch := end.FilterKey == "" && scope.FilterKey != "" &&
					e.Version == event.CurrentVersion && !e.Filter(scope.FilterKey)
				outside := through >= 0 && e.ID != "" && (i > through || otherBranch)
				out = append(out, coveredSource{
					Source:         videoref.Source{EventID: e.ID, Reference: id},
					outsideRequest: outside,
				})
			})
		}
	}
	return out
}
