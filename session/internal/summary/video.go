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
	"slices"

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
	candidates := coveredVideoSources(in.session.Events, end)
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
		if !seen[src.Reference] && (!hasView || visible[src]) {
			next.VideoRefs = append(next.VideoRefs, src.Reference)
			seen[src.Reference] = true
		}
	}
	return next
}

func coveredVideoSources(events []event.Event, end *session.SummaryBoundary) []videoref.Source {
	if end.LastEventID != "" {
		i := slices.IndexFunc(events, func(e event.Event) bool {
			return e.ID == end.LastEventID && e.Timestamp.Equal(end.CutoffAt)
		})
		if i < 0 {
			return nil
		}
		events = events[:i+1]
	}
	var out []videoref.Source
	for i := range events {
		e := &events[i]
		// Legacy time-only windows retain equal timestamps in the tail.
		if e.Response == nil || (end.LastEventID == "" && !e.Timestamp.Before(end.CutoffAt)) {
			continue
		}
		for _, c := range e.Choices {
			videoref.Visit(c.Message, func(id session.VideoReference) {
				out = append(out, videoref.Source{EventID: e.ID, Reference: id})
			})
		}
	}
	return out
}
